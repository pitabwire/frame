SHELL := /bin/bash

.PHONY: help clean build tests

default: format build

ENV_LOCAL_TEST=\
  TEST_DATABASE_URL=postgres://frame:secret@localhost:5435/framedatabase?sslmode=disable \
  POSTGRES_PASSWORD=secret \
  POSTGRES_DB=service_notification \
  POSTGRES_HOST=notification_db \
  POSTGRES_USER=ant

SERVICE		?= $(shell basename `go list`)
VERSION		?= $(shell git describe --tags --always --dirty --match=v* 2> /dev/null || cat $(PWD)/.version 2> /dev/null || echo v0)
PACKAGE		?= $(shell go list)
PACKAGES	?= $(shell go list ./...)
FILES		?= $(shell find . -type f -name '*.go' -not -path "./vendor/*")

help:   ## show this help
	@echo 'usage: make [target] ...'
	@echo ''
	@echo 'targets:'
	@egrep '^(.+)\:\ .*##\ (.+)' ${MAKEFILE_LIST} | sed 's/:.*##/#/' | column -t -c 2 -s '#'

format:
	find . -name '*.go' -not -path './.git/*' -exec sed -i '/^import (/,/^)/{/^$$/d}' {} +
	find . -name '*.go' -not -path './.git/*' -exec goimports -w {} +
	golangci-lint run --fix

clean:  ## go clean
	go clean

fmt:    ## format the go source files
	go fmt ./...

vet:    ## run go vet on the source files
	go vet ./...

doc:    ## generate godocs and start a local documentation webserver on port 8085
	godoc -http=:8085 -index

generate_ping:
	protoc --go_out=./ --go_opt=paths=source_relative --go-grpc_out=./ --go-grpc_opt=paths=source_relative grpcping/frameping.proto


# this command will run all tests in the repo
# INTEGRATION_TEST_SUITE_PATH is used to run specific tests in Golang,
# if it's not specified it will run all tests
tests: ## runs all system tests
	$(ENV_LOCAL_TEST) \
	FILES=$(go list ./...  | grep -v /vendor/);\
	go test ./... -v -run=$(INTEGRATION_TEST_SUITE_PATH)  -coverprofile=coverage.out;\
	RETURNCODE=$$?;\
	if [ "$$RETURNCODE" -ne 0 ]; then\
		echo "unit tests failed with error code: $$RETURNCODE" >&2;\
		exit 1;\
	fi;\
	go tool cover -html=coverage.out -o coverage.html


# Short fuzz run of the credential redactor (seed corpus also runs in `go test`).
FUZZTIME ?= 30s
fuzz-redact: ## fuzz internal/redact for $(FUZZTIME)
	go test ./internal/redact/ -run '^$$' -fuzz=FuzzURLUserinfo -fuzztime=$(FUZZTIME)

# Million-query tenancy scale/soak suite against direct Postgres, PgBouncer
# transaction mode (prepared statements on) and PgBouncer session mode.
# The short form (30k statements/backend) runs with every `go test`.
SCALE_QUERIES ?= 1000000
test-scale: ## tenancy scale/soak suite (FRAME_SCALE_* env tunes it)
	FRAME_SCALE_QUERIES=$(SCALE_QUERIES) FRAME_SCALE_BASELINE=enforce \
		go test ./tenancy/postgres/ -run '^TestTenancyAtScale$$' -count=1 -v -timeout 3h

bench-tenancy: ## tenancy binding benchmarks (latency, allocs, round trips per op)
	go test ./tenancy/postgres/ -run '^$$' -bench BenchmarkBound -benchmem -benchtime 3s -count 3

gen_tls_certificates:
	rm -f tests_runner/*.pem
	# Generate ca file

	openssl req -x509 -newkey rsa:4096 -days 365 -nodes \
			-keyout tests_runner/ca-key.pem -out tests_runner/ca-cert.pem \
			-subj "/C=CN/ST=Busia/L=Kisenyi B/O=Testing Systems Ltd, Inc./OU=Systems /CN=localhost"


	# Generate csr
	openssl req -newkey rsa:4096 -nodes -keyout tests_runner/server-key.pem -out tests_runner/server-req.pem \
			-subj "/C=CN/ST=Busia/L=Kisenyi B/O=Testing Systems Ltd, Inc./OU=Systems /CN=localhost"


	# Generate server certificate
	openssl x509 -req -extfile <(printf "subjectAltName=DNS:localhost")  -in tests_runner/server-req.pem -days 60 -CA tests_runner/ca-cert.pem \
			-CAkey tests_runner/ca-key.pem -CAcreateserial -out tests_runner/server-cert.pem


build: tests ## run all preliminary steps and tests the setup
