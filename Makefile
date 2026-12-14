SHELL := /bin/bash
IMG ?= vllm/vllm-openai:v0.30.0
TAG ?= local
IMAGE_PREFIX ?= mini-maas
OPERATOR_IMG ?= $(IMAGE_PREFIX)/operator:$(TAG)
GATEWAY_IMG ?= $(IMAGE_PREFIX)/gateway:$(TAG)
AUTOSCALER_IMG ?= $(IMAGE_PREFIX)/autoscaler:$(TAG)
FAKE_VLLM_IMG ?= $(IMAGE_PREFIX)/fake-vllm:$(TAG)

DOCKER ?= docker
K3S_CTR ?= sudo k3s ctr
KIND_CLUSTER ?= mini-maas-e2e
GO ?= $(shell command -v go 2>/dev/null || echo /usr/local/go/bin/go)
PYTHON ?= $(shell [ -x .venv/bin/python ] && echo .venv/bin/python || echo python3)

.PHONY: help 10-k3s 11-gpu-runtime 12-verify-gpu 13-image 14-vllm 15-smoke 20-baseline \
	test lint sync-crd images image-operator image-gateway image-autoscaler image-fake-vllm \
	k3s-import kind-load dev-up-mock dev-up-gpu dev-reload-gateway dev-reload-operator dev-down dev-down-gpu e2e

help: ## 显示常用研发与测试命令
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z0-9_-]+:.*?##/ { printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

# --- Stage 1: basic env setup ---
10-k3s: ## 安装单节点 k3s
	@echo "=== Stage 1: basic env setup ==="
	bash ./scripts/10-install-k3s.sh

11-gpu-runtime: ## 给 k3s 注入 NVIDIA runtime 并部署 device-plugin
	@echo "=== Stage 2: GPU runtime setup ==="
	bash ./scripts/11-gpu-runtime.sh

12-verify-gpu: ## 验证 k3s 容器内 GPU 可见
	@echo "=== Stage 3: verify GPU runtime ==="
	bash ./scripts/12-verify-gpu.sh

13-image: ## 拉取 vLLM 镜像并导入 k3s
	@echo "=== Stage 4: pull & import vLLM image ==="
	$(DOCKER) pull $(IMG)
	$(DOCKER) save $(IMG) | $(K3S_CTR) image import -

14-vllm: ## 部署单实例 vLLM 样例
	@echo "=== Stage 5: deploy vllm ==="
	kubectl apply -f deploy/manifests/samples/vllm-qwen2.5-7b-awq.yaml

15-smoke: ## 运行 OpenAI 流式冒烟
	@echo "=== Stage 6: smoke test ==="
	$(PYTHON) ./scripts/smoke_stream.py

20-baseline: ## 运行 steady/burst 基线压测
	@echo "=== baseline testing ==="
	bash ./scripts/20-baseline.sh

# --- Development / Test / Local Containers (100% local, no registry push) ---
sync-crd: ## 生成 CRD 并同步到 deploy/base/operator/crd.yaml
	$(MAKE) -C operator manifests generate
	cp operator/config/crd/bases/serving.mini-maas.io_models.yaml deploy/base/operator/crd.yaml

test: ## 一键运行 gateway、fake-vllm 和 operator（含 envtest + autoscaler）全部单元测试
	cd gateway && $(GO) vet ./... && $(GO) test -race -v ./...
	cd tools/fake-vllm && $(GO) vet ./... && $(GO) test -race -v ./...
	$(MAKE) -C operator test

lint: ## 运行 Go vet / golangci-lint 与 Python ruff 静态检查
	cd gateway && $(GO) vet ./...
	cd tools/fake-vllm && $(GO) vet ./...
	GOTOOLCHAIN=go1.26.0 $(MAKE) -C operator lint
	.venv/bin/ruff check tests/ bench/ scripts/

image-operator: ## 本地构建 operator 镜像
	$(DOCKER) build -t $(OPERATOR_IMG) operator

image-autoscaler: ## 本地构建 autoscaler 镜像
	$(DOCKER) build --target autoscaler -t $(AUTOSCALER_IMG) operator

image-gateway: ## 本地构建 gateway 镜像
	$(DOCKER) build -t $(GATEWAY_IMG) gateway

image-fake-vllm: ## 本地构建 fake-vllm mock 镜像
	$(DOCKER) build -t $(FAKE_VLLM_IMG) tools/fake-vllm

images: image-operator image-autoscaler image-gateway image-fake-vllm ## 本地构建全部组件镜像（不推送远程仓库）

k3s-import: ## 将本地构建的镜像直接导入 k3s containerd
	$(DOCKER) save $(OPERATOR_IMG) $(AUTOSCALER_IMG) $(GATEWAY_IMG) $(FAKE_VLLM_IMG) | $(K3S_CTR) images import -

kind-load: ## 将本地构建的镜像加载到 Kind 集群（KIND_CLUSTER 可覆盖）
	kind load docker-image --name $(KIND_CLUSTER) $(OPERATOR_IMG) $(AUTOSCALER_IMG) $(GATEWAY_IMG) $(FAKE_VLLM_IMG)

dev-up-mock: images k3s-import ## 本地 k3s 一键部署无卡 mock 全套联调环境
	kubectl apply -f deploy/base/operator/crd.yaml
	kubectl wait --for=condition=Established crd/models.serving.mini-maas.io --timeout=30s
	kubectl apply -k deploy/overlays/dev-mock
	kubectl -n mini-maas rollout restart deploy/gateway
	kubectl -n mini-maas rollout status deploy/maas-operator --timeout=120s
	kubectl -n mini-maas rollout status deploy/gateway --timeout=120s

dev-up-gpu: image-operator image-autoscaler image-gateway ## 本地 4090 k3s 一键部署真实 GPU + 观测环境
	$(DOCKER) save $(OPERATOR_IMG) $(AUTOSCALER_IMG) $(GATEWAY_IMG) | $(K3S_CTR) images import -
	kubectl apply -f deploy/base/operator/crd.yaml
	kubectl wait --for=condition=Established crd/models.serving.mini-maas.io --timeout=30s
	kubectl apply -k deploy/overlays/local-gpu
	kubectl -n mini-maas rollout restart deploy/gateway
	kubectl -n mini-maas rollout status deploy/maas-operator --timeout=120s
	kubectl -n mini-maas rollout status deploy/gateway --timeout=120s

dev-reload-gateway: image-gateway ## 修改 gateway 代码后秒级重编、导入并热重启
	$(DOCKER) save $(GATEWAY_IMG) | $(K3S_CTR) images import -
	kubectl -n mini-maas rollout restart deploy/gateway
	kubectl -n mini-maas rollout status deploy/gateway --timeout=120s

dev-reload-operator: image-operator ## 修改 operator 代码后秒级重编、导入并热重启
	$(DOCKER) save $(OPERATOR_IMG) | $(K3S_CTR) images import -
	kubectl -n mini-maas rollout restart deploy/maas-operator
	kubectl -n mini-maas rollout status deploy/maas-operator --timeout=120s

e2e: ## 对当前已部署的 dev-mock 集群跑全量 E2E（pytest + prefix_affinity + 扩缩容）
	bash ./scripts/run-e2e.sh

dev-down: ## 清理 dev-mock 部署（保留 CRD 与基础环境）
	kubectl delete -k deploy/overlays/dev-mock --ignore-not-found

dev-down-gpu: ## 清理 local-gpu 部署（含观测栈，保留 CRD 与本地模型缓存）
	kubectl delete -k deploy/overlays/local-gpu --ignore-not-found
