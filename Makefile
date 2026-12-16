export GOTOOLCHAIN := local

.PHONY: build test vet clean

build:
	go build -o bin/smc ./cmd/smc

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -rf bin
