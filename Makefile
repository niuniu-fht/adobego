.PHONY: test race build run
test:
	go test ./...
race:
	go test -race ./...
build:
	go build ./cmd/adobe2api
run:
	go run ./cmd/adobe2api
