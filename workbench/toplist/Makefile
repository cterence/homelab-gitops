.DEFAULT_GOAL := dev
DB := .dev/toplist.db

.PHONY: dev server web clean

# vite serves the live UI with HMR; the go server serves the API on :8080
dev: web/dist
	$(MAKE) -j2 server web

server:
	mkdir -p .dev
	go run . --token dev --db $(DB)

web:
	cd web && npm run dev

web/node_modules:
	cd web && npm ci

# go:embed needs dist to exist even though vite serves the live UI
web/dist: web/node_modules
	cd web && npm run build

clean:
	rm -rf .dev web/dist
