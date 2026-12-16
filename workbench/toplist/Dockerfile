# Build stage: Kaniko clones the repo into a scratch context and runs this
# Dockerfile, so the source tree is available. The frontend is built first so
# the Go embed picks it up; web/dist is also committed for offline go test.
FROM mirror.gcr.io/library/node:26-alpine@sha256:df75aada7d777a1df91caffb68473c444bd6c9704280d878e6d66b4f638a58d3 AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ .
RUN npm run build

# We compile the Go binary with CGO disabled for a static distroless-friendly
# binary (modernc.org/sqlite is pure Go).
FROM mirror.gcr.io/library/golang:1.27-alpine@sha256:5f45016684b61f62471a0fb44e9f5db16a4583df2cd2897c8e601123415c124d AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /web/dist web/dist
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/toplist .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/toplist /usr/local/bin/toplist
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/toplist"]

LABEL org.opencontainers.image.title="toplist"
