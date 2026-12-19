export GOTOOLCHAIN := local

.PHONY: build install test vet clean

build:
	go build -o bin/smc ./cmd/smc

install:
	go install ./cmd/smc

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -rf bin
