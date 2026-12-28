.PHONY: setup build test vet clean

setup:
	./scripts/prepare-deps.sh

build: setup
	mkdir -p bin
	go build -o bin/esim-smsd ./cmd/esim-smsd

test: setup
	go test -race -count=1 ./...
	go test -race -count=1 github.com/damonto/ims-go/ims/registration github.com/damonto/ims-go/ims/voice

vet: setup
	go vet ./...

clean:
	rm -rf .deps bin
