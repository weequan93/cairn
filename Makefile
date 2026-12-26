ifneq ($(wildcard .tools/go/bin/go),)
GO ?= .tools/go/bin/go
GOFMT ?= .tools/go/bin/gofmt
export PATH := $(CURDIR)/.tools/go/bin:$(PATH)
export GOPATH := $(CURDIR)/.tools/gopath
export GOCACHE := $(CURDIR)/.tools/cache
endif
export NODE_PATH := $(CURDIR)/tests/node_modules
export GOTELEMETRY := off
GO ?= go
GOFMT ?= gofmt
PYTHON ?= python3
FUZZTIME ?= 20s
native_verbose = $(if $(filter 1,$(NATIVE_VERBOSE)),--verbose)
ifneq ($(wildcard .tools/apache-maven-3.9.12/bin/mvn),)
MVN ?= .tools/apache-maven-3.9.12/bin/mvn -Dmaven.repo.local="$(CURDIR)/.tools/m2"
export MAVEN_OPTS := -Duser.home=$(CURDIR)/.tools
endif
MVN ?= mvn
ifneq ($(wildcard .tools/bin/helm),)
vector: export HELM ?= $(CURDIR)/.tools/bin/helm
endif
ifneq ($(wildcard .tools/bin/minio),)
minio: export CAIRN_TEST_MINIO_BINARY ?= $(CURDIR)/.tools/bin/minio
endif
ifneq ($(wildcard .tools/browsers),)
browser accessibility prototype grafana: export PLAYWRIGHT_BROWSERS_PATH ?= $(CURDIR)/.tools/browsers
endif

.PHONY: build run dev test check race fuzz smoke local-soak local-cost-baseline ha-regression docs network browser accessibility prototype sdks cloud minio docker compose-test mixed-load vector grafana quickstart package package-linux package-test release-gate upgrade-test release-matrix release-download-test platform-matrix platform-preflight k8s-live native-test incident-test native-incidents native-all native-load java-fixtures native-integrations incident-integrations

build:
	$(GO) build -mod=readonly -o cairn .

dev:
	./scripts/dev.sh

run: build
	./cairn

test:
	$(GO) test -mod=readonly ./...

check: test
	@test -z "$$($(GOFMT) -l *.go sdk/go/*.go tests/sdk/*.go tests/minio/*.go)" || { $(GOFMT) -l *.go sdk/go/*.go tests/sdk/*.go tests/minio/*.go; exit 1; }
	$(GO) vet -mod=readonly ./...
	$(PYTHON) -m json.tool deploy/config.example.json > /dev/null
	$(PYTHON) -m compileall -q scripts sdk/python/cairn_logs
	$(PYTHON) scripts/test_agent_eval.py
	$(PYTHON) scripts/test_investigate.py
	$(PYTHON) scripts/test_incident_drills.py
	$(PYTHON) scripts/test_benchmark.py
	PYTHONPATH=scripts $(PYTHON) -m unittest scripts/test_cost_baseline.py scripts/test_verify_release_assets.py scripts/test_local_cost_baseline.py scripts/test_kubernetes_live_unit.py
	@if test -x .tools/bin/helm; then HELM="$(CURDIR)/.tools/bin/helm" $(PYTHON) scripts/test_helm_chart.py; fi
	bash -n deploy/vector/install.sh
	sh -n deploy/vector/start.sh

race:
	$(GO) test -race -count=1 ./...

fuzz:
	@for target in FuzzNormalizeAliases FuzzTextParserPreservesMessage FuzzFoldIndex; do \
		echo "Running $$target"; \
		$(GO) test -mod=readonly -run '^$$' -fuzz "^$$target$$" -fuzztime=$(FUZZTIME) -parallel=2 . || exit 1; \
	done

quickstart: build
	$(PYTHON) scripts/test_quickstart.py
	$(PYTHON) scripts/test_guides.py

package: docs
	$(PYTHON) scripts/package.py

package-test: build package
	$(PYTHON) scripts/test_package.py dist/cairn-$$(./cairn version)-$$($(GO) env GOOS)-$$($(GO) env GOARCH).tar.gz

release-gate: package package-test release-matrix
	@echo "PASS release gate"

upgrade-test: build
	@test -n "$(OLD_BINARY)" || { echo 'Usage: make upgrade-test OLD_BINARY=/path/to/trusted/cairn-0.2.x'; exit 2; }
	$(PYTHON) scripts/test_upgrade.py "$(OLD_BINARY)"

release-matrix:
	$(PYTHON) scripts/test_release_matrix.py

release-download-test:
	@if test -n "$$CAIRN_GITHUB_REPO"; then \
		$(PYTHON) scripts/verify_release_assets.py --github-repo "$$CAIRN_GITHUB_REPO"; \
	else \
		test -n "$$CAIRN_RELEASE_BASE_URL" || { echo 'Set CAIRN_RELEASE_BASE_URL or CAIRN_GITHUB_REPO'; exit 1; }; \
		$(PYTHON) scripts/verify_release_assets.py --base-url "$$CAIRN_RELEASE_BASE_URL"; \
	fi

platform-matrix:
	$(PYTHON) scripts/test_platform_matrix.py

platform-preflight:
	@test -n "$(ARCHIVE)" || { echo 'Usage: make platform-preflight ARCHIVE=/path/to/cairn-0.2.3-platform.tar.gz [DATA_DIR=data]'; exit 2; }
	$(PYTHON) scripts/platform_preflight.py "$(ARCHIVE)" --data-dir "$(if $(DATA_DIR),$(DATA_DIR),data)" $(if $(REQUIRE_PLATFORM),--require-platform "$(REQUIRE_PLATFORM)")

k8s-live:
	$(PYTHON) scripts/test_kubernetes_live.py $(if $(KUBE_CONTEXT),--context "$(KUBE_CONTEXT)") $(if $(K8S_NAMESPACE),--namespace "$(K8S_NAMESPACE)") $(if $(K8S_ENDPOINT),--endpoint "$(K8S_ENDPOINT)") $(if $(K8S_SERVICE),--service "$(K8S_SERVICE)") $(if $(K8S_SECRET),--existing-secret "$(K8S_SECRET)") $(if $(K8S_SECRET_KEY),--secret-key "$(K8S_SECRET_KEY)")

package-linux: docs
	$(MAKE) docker
	$(PYTHON) scripts/package.py --docker-image cairn:verification

smoke: build
	$(PYTHON) scripts/smoke.py

local-soak: build
	@PYTHONPATH=scripts $(PYTHON) scripts/local_soak.py

local-cost-baseline: build
	@PYTHONPATH=scripts $(PYTHON) scripts/local_cost_baseline.py

ha-regression: build
	@$(PYTHON) scripts/test_ha_regression.py

# Requires a local Ollama service with a tool-capable model already installed.
native-test: build
	$(PYTHON) scripts/agent_eval.py --native $(native_verbose)

incident-test: build
	$(PYTHON) scripts/test_incident_drills.py --live
	$(PYTHON) scripts/test_diagnostic_fields.py
	$(PYTHON) scripts/test_diagnostic_fields.py --collectors

.PHONY: native-fields
native-fields: build
	$(PYTHON) scripts/test_diagnostic_fields.py --native
	$(PYTHON) scripts/test_diagnostic_fields.py --collectors --native

native-incidents: build
	$(PYTHON) scripts/agent_eval.py --native --suite incidents $(native_verbose)

native-all: build
	$(PYTHON) scripts/agent_eval.py --native --suite all $(native_verbose)

# A single ERROR event separates the busiest service from the runners-up.
native-load: docker
	$(PYTHON) scripts/benchmark.py --batches 450 --batch-size 2001 --days 7 --native $(native_verbose)

docs:
	$(PYTHON) scripts/build_docs.py
	$(PYTHON) scripts/check_docs.py

network:
	CAIRN_TEST_NETWORK=1 $(GO) test -count=1 -timeout=60s -v -run '^TestNetworkProtocols$$' .

browser: build
	node --test tests/browser/*.test.mjs
	node tests/browser/console.cjs

accessibility: build
	CAIRN_A11Y=1 UI_BROWSER=chromium node tests/browser/console.cjs

prototype:
	node tests/browser/prototype.cjs

java-fixtures:
	$(MVN) -q -f sdk/java/pom.xml package dependency:build-classpath -Dmdep.outputFile=target/classpath.txt

sdks: build java-fixtures
	node --test tests/sdk/delivery.test.cjs
	$(PYTHON) scripts/test_sdk_delivery.py
	$(PYTHON) scripts/test_sdks.py
	$(PYTHON) scripts/test_sdk_incidents.py

.PHONY: native-sdks
native-sdks: build
	$(PYTHON) scripts/test_sdk_incidents.py --native

incident-integrations: build java-fixtures
	$(PYTHON) scripts/test_native_integrations.py

native-integrations: build java-fixtures
	$(PYTHON) scripts/test_native_integrations.py --native $(native_verbose)

.PHONY: incident-chains native-chains
incident-chains: build
	$(PYTHON) scripts/test_incident_chains.py

native-chains: build
	$(PYTHON) scripts/test_incident_chains.py --native --verbose

cloud: build
	$(PYTHON) scripts/test_cloud.py

minio:
	@test -n "$$CAIRN_TEST_MINIO_BINARY" || { echo 'Set CAIRN_TEST_MINIO_BINARY to a MinIO executable'; exit 1; }
	$(GO) test -count=1 -timeout=75s -v -run '^TestMinIO$$' .

docker:
	docker build -t cairn:verification .

mixed-load: docker
	CAIRN_TEST_LOAD=1 $(GO) test -v -count=1 -timeout=3m -run '^TestMixedProtocolLoad$$' .

.PHONY: archive-load
archive-load:
	docker build --target archive-test -t cairn:archive-test .
	docker run --rm --network=none --cpus=1 --memory=1g --memory-swap=1g --cap-drop=ALL --security-opt=no-new-privileges cairn:archive-test

compose-test: docker
	$(PYTHON) scripts/test_compose.py

vector: docker
	$(PYTHON) scripts/test_vector.py

grafana: docker
	node tests/browser/grafana.cjs
