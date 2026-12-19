export GOTOOLCHAIN := local

.PHONY: build install test vet fmt clean

build:
	go build -o bin/smc ./cmd/smc

install:
	go install ./cmd/smc

test:
	go test ./...

vet:
	go vet ./...
	@out=$$(gofmt -l cmd internal prompts); test -z "$$out" || { echo "not gofmt'd (run make fmt):"; echo "$$out"; exit 1; }

fmt:
	gofmt -w cmd internal prompts

clean:
	rm -rf bin
