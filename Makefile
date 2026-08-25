BIN := bin
GOFLAGS ?=

.PHONY: all build bot agent test race vet fmt check run-bot run-agent clean ci lint coverage

all: check build

build: bot agent

bot:
	go build $(GOFLAGS) -o $(BIN)/bot ./cmd/bot

agent:
	go build $(GOFLAGS) -o $(BIN)/agent ./cmd/agent

test:
	go test ./...

# The security-critical paths involve goroutines, approvals and a websocket
# hub, so the race detector is part of the normal check.
race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

check: vet race

run-bot: bot
	./$(BIN)/bot -config configs/config.yaml

run-agent: agent
	./$(BIN)/agent -config configs/agent.yaml

# Validate the agent sandbox without connecting to anything.
check-agent: agent
	./$(BIN)/agent -config configs/agent.yaml -check

clean:
	rm -rf $(BIN)

# Reproduce what Jenkins runs, locally.
.PHONY: ci lint coverage
ci: lint
	./.ci/test.sh
	go build ./...

lint:
	./.ci/lint.sh

coverage:
	./.ci/test.sh
