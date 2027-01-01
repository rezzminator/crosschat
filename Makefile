# The checks GitHub runs on a pull request to main (.github/workflows/ci.yml),
# runnable here first: `make release-check` runs them all.
GO_VERSION := $(shell awk '/^go /{print $$2}' go.mod)
# go.mod's toolchain exactly, as setup-go gives CI; build-release.sh refuses any other.
export GOTOOLCHAIN := go$(GO_VERSION)
# CI=true on runners, where setup-node gives Node 22.
NODE := $(if $(CI),,mise exec node@22 --)
# dev-install's output: point CROSSCHAT_BIN at it to run `claude --plugin-dir plugins/crosschat` on a local build.
DEV_BIN := $(CURDIR)/tmp/dev/crosschat

# Semver order: a release sorts after its own pre-releases (0.1.0 > 0.1.0-dev.2), which sort -V gets wrong.
define VERSION_PAST
import sys
def key(v):
    core, _, pre = v.split("+")[0].partition("-")
    ids = [(0, int(i), "") if i.isdigit() else (1, 0, i) for i in pre.split(".")] if pre else []
    return [int(x) for x in core.split(".")], not pre, ids
base, version = sys.argv[1:]
if key(version) <= key(base):
    sys.exit(f"release: version {version} does not move past main's {base}")
print(f"release: version {version} moves past main's {base}")
endef
export VERSION_PAST

.PHONY: release-check check build dev-install leak release skills

release-check: check release

build:
	go build ./...

# Codex's plugin skills, built from plugins/crosschat/commands/ (the one source).
skills:
	scripts/build-skills.sh

dev-install:
	go build -o $(DEV_BIN) ./cmd/crosschat
	@echo "built $(DEV_BIN)"
	@echo "export CROSSCHAT_BIN=$(DEV_BIN)"

# The whole local gate, the leak scan last: a run with no terms still reports every other check.
check:
	unformatted=$$(sh -c '"$$(go env GOROOT)/bin/gofmt" -l .'); \
	test -z "$$unformatted" || { printf '%s\n' "$$unformatted"; exit 1; }
	go build ./... && go vet ./... && go test ./...
	CGO_ENABLED=1 go test -race ./internal/registry ./internal/waker ./internal/worker ./internal/tools
	@if [ -f plugins/crosschat/opencode.test.mjs ]; then $(NODE) node --test plugins/crosschat/opencode.test.mjs; else echo "check: plugins/crosschat/opencode.test.mjs absent, Node test skipped"; fi
	$(NODE) node --test plugins/crosschat/omp.test.mjs plugins/crosschat/omp-loader.test.mjs
	$(NODE) node --test tests/claude-module.test.mjs
	scripts/build-skills.sh --check
	claude plugin validate --strict plugins/crosschat
	scripts/release-check.sh
	$(MAKE) --no-print-directory leak

# LEAK_TERMS names the terms file (CI writes the secret to one); unset, scripts/leak-terms.txt.
leak: SHELL := bash
leak:
	git ls-files -z | xargs -0 scripts/leak-check.sh --files

# The version must move past main's VERSION, then the committed sums must match a fresh build.
release:
	git rev-parse --verify --quiet origin/main >/dev/null || { echo "release: origin/main not found; fetch it first" >&2; exit 1; }
	base=$$(git show origin/main:VERSION 2>/dev/null); \
	python3 -c "$$VERSION_PAST" "$${base:-0.0.0}" "$$(cat VERSION)"
	scripts/release-check.sh --release
	v=$$(cat VERSION); \
	awk -v heading="## [$$v]" 'index($$0, heading) == 1 { found = 1; next } found && /^## \[/ { exit } found' CHANGELOG.md | grep -q '' \
	  || { echo "release: CHANGELOG.md section for $$v yields no release notes" >&2; exit 1; }
