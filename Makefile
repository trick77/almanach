# The Go module lives in backend/; docs and compose are at the root.
VERSION ?= dev

# ship:begin (owned by ship init)
# The gate: everything CI checks, configured in ship.yaml. ship's branch stable (the newest master its CI passed), as
# the pre-push hook and the workflows run it: its sha asked of GitHub (a proxy lags on @stable). A local ship:
# SHIP_CMD=<go-installed binary>, one name for here and the hook, so make check and the push gate never run different
# ships.
# Exactly refs/heads/stable (ls-remote matches by suffix), a 40-hex sha or nothing runs, as in the workflows.
SHIP_CMD ?= sha=$$(git ls-remote https://github.com/trick77/ship refs/heads/stable | \
		awk '$$2 == "refs/heads/stable" { print $$1 }'); \
	echo "$$sha" | grep -Eqx '[0-9a-f]{40}' || \
		{ echo "cannot resolve ship's stable on GitHub: '$$sha' (git ls-remote, error above)"; exit 1; }; \
	go run github.com/trick77/ship@$$sha

.PHONY: check hooks lint

check:
	$(SHIP_CMD) check

hooks:
	$(SHIP_CMD) hooks

# Quick lint while editing, at the version check runs.
lint:
	$(SHIP_CMD) lint
# ship:end

.PHONY: fe-build fe-test build test

# The find, rather than emptyOutDir: vite runs with emptyOutDir false so the
# tracked dist/.gitkeep survives (//go:embed all:dist needs a non-empty
# directory in a fresh clone), which means stale hashed assets from an
# earlier build would otherwise accumulate in the binary.
fe-build:
	find backend/web/dist -mindepth 1 ! -name '.gitkeep' -delete
	cd ui && npm ci && npm run build

# npm run test does not typecheck on its own; npm run build is `tsc -b &&
# vite build`, which is where the gate gets its typecheck from.
fe-test:
	cd ui && npx tsc -b && npm run test -- --run

build: fe-build
	cd backend && CGO_ENABLED=0 go build -trimpath \
		-ldflags="-s -w -X github.com/trick77/ship/kit/version.Version=$(VERSION)" \
		-o ../bin/almanach ./cmd/almanach

test:
	cd backend && go test -race ./...

# The local stack: compose.yaml with compose.dev.yaml on top, on
# 127.0.0.1:8081, no sign-in. compose.dev.env comes after .env, so its
# stand-ins satisfy compose.yaml's checks; .env holds the gateway and the
# model. data/ and repos/ are created first, so Docker never creates them
# owned by root; dev-down keeps them.
DEV_COMPOSE = docker compose --env-file .env --env-file compose.dev.env -f compose.yaml -f compose.dev.yaml

.PHONY: dev dev-down
dev:
	@test -f .env || { echo "no .env: cp .env.example .env, then fill in the gateway and the model"; exit 1; }
	mkdir -p data repos
	$(DEV_COMPOSE) up --build

dev-down:
	$(DEV_COMPOSE) down

# The prompt eval: full baseline runs of EVAL_REPOS (slug=url, one project)
# through a real model, the pages written to EVAL_OUT. Paid calls, never in
# check or CI. EVAL_ENV is a file exporting EVAL_API_KEY, outside the
# repository; it goes to EVAL_KEY_VAR, the key variable of EVAL_MODEL's
# llmwire provider. Every prompt is kept under EVAL_OUT/prompts;
# EVAL_RUN=TestPromptReplay EVAL_PROMPT=<file> sends one again.
EVAL_REPOS ?= almanach=https://github.com/trick77/almanach,rongo=https://github.com/trick77/rongo
EVAL_MODEL ?= mimo-v2.6-pro
EVAL_KEY_VAR ?= LLMWIRE_MIMO_API_KEY
EVAL_EFFORT ?=
EVAL_OUT ?= $(CURDIR)/.prompt-eval
EVAL_RUN ?= TestPromptEval
EVAL_PROMPT ?=

# Paths made absolute, a leading ~/ expanded (an argument's ~ reaches make
# as is): the recipe changes directory, go test runs in the package's, and
# sh's "." looks a bare name up on PATH only. No spaces in them.
evalpath = $(if $(1),$(abspath $(patsubst ~/%,$(HOME)/%,$(1))))

# The pages an eval wrote (EVAL_OUT/*.json) loaded into EVAL_DB, a new
# SQLite file, for the UI: serve it as BACKEND_DB_PATH with
# BACKEND_REPOS_DIR set. No model call, no key.
EVAL_DB ?=

.PHONY: prompt-eval-db
prompt-eval-db:
	@test -n "$(EVAL_DB)" || { echo "EVAL_DB=<new .db file> required"; exit 1; }
	cd backend && EVAL_REPOS="$(EVAL_REPOS)" EVAL_OUT="$(call evalpath,$(EVAL_OUT))" EVAL_DB="$(call evalpath,$(EVAL_DB))" \
		go test -run '^TestEvalLoad$$' -count=1 -v ./internal/consolidate/

.PHONY: prompt-eval
prompt-eval:
	@test -n "$(EVAL_ENV)" || { echo "EVAL_ENV=<file exporting EVAL_API_KEY> required"; exit 1; }
	. "$(call evalpath,$(EVAL_ENV))" && cd backend && $(EVAL_KEY_VAR)="$$EVAL_API_KEY" EVAL_REPOS="$(EVAL_REPOS)" \
		EVAL_MODEL="$(EVAL_MODEL)" EVAL_EFFORT="$(EVAL_EFFORT)" EVAL_OUT="$(call evalpath,$(EVAL_OUT))" \
		EVAL_PROMPT="$(call evalpath,$(EVAL_PROMPT))" go test -run '^$(EVAL_RUN)$$' -count=1 -timeout 3h -v ./internal/consolidate/
