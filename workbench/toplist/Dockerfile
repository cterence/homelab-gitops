# Build stage: Kaniko clones the repo into a scratch context and runs this
# Dockerfile, so the source tree is available. The frontend is built first so
# the Go embed picks it up; web/dist is also committed for offline go test.
FROM mirror.gcr.io/library/node:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ .
RUN npm run build

# We compile the Go binary with CGO disabled for a static distroless-friendly
# binary (modernc.org/sqlite is pure Go).
FROM mirror.gcr.io/library/golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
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
