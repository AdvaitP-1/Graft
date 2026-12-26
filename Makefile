.PHONY: test m0

test:
	go vet ./...
	go test -race -count=1 ./...

m0:
	@bash tools/m0/lab.sh
