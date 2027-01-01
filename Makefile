.PHONY: build test install clean

build: web/monaco/loader.js
	go build -o agd .

test: web/monaco/loader.js
	go vet ./...
	go test ./...

install: build
	install -Dm755 agd $(HOME)/.local/bin/agd

# Monaco is copied out of node_modules so that go:embed can include it.
web/monaco/loader.js: package.json package-lock.json
	npm ci --ignore-scripts --no-audit --no-fund
	rm -rf web/monaco
	cp -r node_modules/monaco-editor/min/vs web/monaco
	touch $@

clean:
	rm -rf agd node_modules web/monaco
