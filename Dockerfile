FROM golang:1.27.4 AS build
ARG VERSION=dev
ARG COMMIT=
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/Vasant18/rewind/internal/buildinfo.Version=${VERSION} -X github.com/Vasant18/rewind/internal/buildinfo.Commit=${COMMIT}" \
    -o /out/ ./cmd/rewind ./cmd/rewindd ./cmd/rewind-demo ./cmd/rewind-rogue

FROM alpine:3.22
# Two users: the vault's, which owns the stores, and the agent's, which does not.
RUN adduser -D -u 10001 rewind && adduser -D -u 10002 agent \
 && install -d -o rewind -g rewind -m 700 /var/lib/rewind \
 && install -d -o rewind -g rewind -m 755 /run/rewind \
 && install -d -o agent -g agent -m 755 /work
COPY --from=build /out/ /usr/local/bin/
USER rewind
VOLUME ["/var/lib/rewind"]
ENTRYPOINT ["rewindd"]
CMD ["-root", "/var/lib/rewind", "-socket", "/run/rewind/vault.sock"]
