TFPLUGINDOCS = go run github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs@v0.25.0
GOLANGCI     = go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.7.2

default: fmt lint build generate

build:
	go build -v ./...

install: build
	go install -v ./...

lint:
	$(GOLANGCI) run

generate:
	terraform fmt -recursive ./examples/
	$(TFPLUGINDOCS) generate --provider-name arc

fmt:
	gofmt -s -w -e .

test:
	go test -v -cover -timeout=120s ./...

# Needs a running Arc: ARC_ENDPOINT, ARC_TOKEN (admin). Optional:
# ARC_ACC_ENTERPRISE=1 (RBAC, governance), ARC_ACC_TIERING=1 (tiering).
testacc:
	TF_ACC=1 go test -v -cover -timeout 30m ./internal/provider/

.PHONY: build install lint generate fmt test testacc
