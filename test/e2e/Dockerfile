# Builds one of the e2e helper binaries (backend or runner) from the repo root.
# The build context must be the repo root so go.mod/go.sum resolve.
#   docker build -f test/e2e/Dockerfile --build-arg PKG=backend .
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG PKG
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/app ./test/e2e/${PKG}

FROM alpine:3.20
COPY --from=build /out/app /usr/local/bin/app
ENTRYPOINT ["/usr/local/bin/app"]
