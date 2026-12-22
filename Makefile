GO ?= go
BINARY := build/sqlite

.PHONY: all test race vet fmt build clean fuzz

all: test build

build:
	@mkdir -p build
	$(GO) build -trimpath -o $(BINARY) ./cmd/sqlite

# The suite carries the interop write differential and the full text merge and churn
# tests. They are independent and mostly file bound, so the tests run in parallel: on
# pok56 that took the wall time from 339 s to 264 s. Past four at a time the host
# saturates instead of speeding up (twenty four at once cost 288 s, one at a time 369 s),
# so the ceiling is four here and a faster host can raise it: make test TESTPAR=16.
TESTPAR ?= 4
TESTFLAGS := -timeout=600s -parallel $(TESTPAR)

test:
	$(GO) test $(TESTFLAGS) ./...

race:
	$(GO) test $(TESTFLAGS) -race ./...

vet:
	$(GO) vet ./...

# fuzz runs each fuzz target briefly; FUZZTIME overrides the duration.
FUZZTIME ?= 20s
fuzz:
	@for f in FuzzDecodeRecord FuzzParsePageHeader FuzzParseHeader FuzzParseSQL; do \
		echo "== $$f"; \
		$(GO) test -run XXX -fuzz $$f -fuzztime $(FUZZTIME) -timeout 10m . || exit 1; \
	done

fmt:
	gofmt -w $$($(GO) list -f '{{.Dir}}' ./...)

clean:
	rm -rf build
