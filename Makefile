.PHONY: up down logs migrate-up migrate-down psql build test vet

ifneq (,$(wildcard .env))
include .env
export
endif

up:
	docker compose up -d --wait

down:
	docker compose down

logs:
	docker compose logs -f postgres

migrate-up:
	@for f in $$(ls -1 migrations/*.up.sql | sort); do \
		echo "Applying $$f..."; \
		docker compose exec -T postgres psql -v ON_ERROR_STOP=1 -U "$(POSTGRES_USER)" -d "$(POSTGRES_DB)" < "$$f"; \
	done

migrate-down:
	@for f in $$(ls -1r migrations/*.down.sql | sort -r); do \
		echo "Reverting $$f..."; \
		docker compose exec -T postgres psql -v ON_ERROR_STOP=1 -U "$(POSTGRES_USER)" -d "$(POSTGRES_DB)" < "$$f"; \
	done

psql:
	docker compose exec postgres psql -U "$(POSTGRES_USER)" -d "$(POSTGRES_DB)"

build:
	go build -o bin/core-ledger ./cmd/server

test:
	go test -p 1 -race -v -count=1 ./...

vet:
	go vet ./...
