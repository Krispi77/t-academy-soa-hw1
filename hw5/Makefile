.PHONY: up test test-unit test-integration down

up:
	docker compose up --build -d

test-unit:
	go test ./...

test: test-integration

test-integration:
	docker compose up --build -d
	docker compose --profile test run --rm integration-test

down:
	docker compose down
