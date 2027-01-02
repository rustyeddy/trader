BIN := bin/trader
INSTALL_DIR := $(HOME)/go/bin

# VERSION is the release tag this build is at (v0.5.0), or how far past it
# (v0.5.0-12-gabc1234, plus -dirty with uncommitted changes), for `trader version`.
VERSION := $(shell git describe --tags --match 'v[0-9]*.[0-9]*.[0-9]*' --always --dirty 2>/dev/null)

# LINT_VERSION is pinned so `make lint` behaves identically for every
# contributor and in CI, rather than silently changing behavior when a
# new golangci-lint release adds or reconfigures linters.
LINT_VERSION := v2.13.0

.PHONY: all check backup-test install-backup tidy-check fmt-check test emax-check race cover vet lint smoke build install run clean lint-offline

all: check build

# The verification gate: the same steps, in the same order, as CI.
# The gates run one after another even under `make -j`, so a later gate never
# runs when an earlier one fails.
check:
	$(MAKE) tidy-check
	$(MAKE) fmt-check
	$(MAKE) vet
	$(MAKE) lint
	$(MAKE) test
	$(MAKE) race
	$(MAKE) backup-test

# tidy-check fails when go.mod/go.sum are not what `go mod tidy` would
# produce, without modifying them. CI runs this same target.
tidy-check:
	go mod tidy -diff

fmt-check:
	@out=$$(gofmt -l .) || exit 1; \
	if [ -n "$$out" ]; then echo "gofmt needs to run on:"; echo "$$out"; exit 1; fi

test:
	go test ./...

# emax-check runs only the test that pins the six EMAX summaries, which `make
# test` runs too, so that an agency run shows its result by name (.agency.json).
# It fails when the test fails or is gone.
EMAX_TEST := TestNewRootCmd_EMAXSummariesMatchTheBaseline

emax-check:
	@go test ./cmd/trader -count=1 -v -run '^$(EMAX_TEST)$$' | grep '^--- PASS: $(EMAX_TEST) ' || \
	{ echo "emax-check: the EMAX summaries changed, or $(EMAX_TEST) did not run; see make test"; exit 1; }

race:
	go test -race ./...

cover:
	mkdir -p bin
	go test -coverprofile=bin/cover.out ./... && go tool cover -func=bin/cover.out

vet:
	go vet ./...

lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(LINT_VERSION) run ./...

# lint-offline is lint for where there is no network, as in an agency run
# (.agency.json): it runs an installed golangci-lint, and only one at
# LINT_VERSION. Nothing is downloaded, neither a module nor a Go toolchain.
GOLANGCI_LINT ?= golangci-lint

lint-offline:
	@got=$$($(GOLANGCI_LINT) version --short) || \
	{ echo "lint-offline: cannot run $(GOLANGCI_LINT); it needs golangci-lint $(LINT_VERSION)"; exit 1; }; \
	if [ "$$got" != "$(LINT_VERSION:v%=%)" ]; then \
	echo "lint-offline: $(GOLANGCI_LINT) is version $$got, want $(LINT_VERSION)"; exit 1; fi
	GOPROXY=off GOTOOLCHAIN=local $(GOLANGCI_LINT) run ./...

# smoke runs the opt-in live OANDA check (not part of `make check`). It needs
# TRADER_OANDA_TOKEN in your shell (never on a command line) and writes only to a
# temp directory. For a live-account token also set
# TRADER_OANDA_BASE_URL=https://api-fxtrade.oanda.com.
# The full output goes to bin/smoke.log; stdout gets only the verdict.
SMOKE_LOG := bin/smoke.log

smoke:
	@mkdir -p bin
	@go test -tags oandasmoke ./cmd/trader -run TestSmokeOANDA -v -count=1 > $(SMOKE_LOG) 2>&1; rc=$$?; \
	if [ $$rc -eq 0 ]; then echo "smoke: PASS (log: $(SMOKE_LOG))"; else echo "smoke: FAIL (log: $(SMOKE_LOG))"; fi; \
	exit $$rc

build:
	go build -ldflags "-X main.gitDescribe=$(VERSION)" -o $(BIN) ./cmd/trader

# install copies the built binary to $(INSTALL_DIR) (~/go/bin), which is
# usually on PATH, so `trader` runs from anywhere.
install: build
	mkdir -p "$(INSTALL_DIR)"
	install -m 0755 $(BIN) "$(INSTALL_DIR)/trader"

# backup-test tests the market data backup scripts against temporary directories.
# It needs rsync, zstd and flock.
backup-test:
	etc/backup/test-market-data-backup

# install-backup copies the backup scripts to $(BACKUP_INSTALL_DIR). It is not part
# of `install`: installing them is a cutover (docs/market-data-backup.org).
BACKUP_INSTALL_DIR ?= $(HOME)/.local/bin

install-backup:
	mkdir -p "$(BACKUP_INSTALL_DIR)"
	install -m 0755 etc/backup/market-data-backup etc/backup/market-data-backup-check etc/backup/market-data-pack-raw etc/backup/market-data-restore "$(BACKUP_INSTALL_DIR)/"

run:
	go run ./cmd/trader

clean:
	rm -rf bin
