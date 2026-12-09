# syntax=docker/dockerfile:1

FROM golang:1.27 AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

RUN --mount=type=cache,target=/go/pkg/mod \
	--mount=type=cache,target=/root/.cache/go-build \
	make build-headless BIN=/out/ouro

FROM debian:bookworm-slim

ARG UID=1000
ARG GID=1000

RUN apt-get update && apt-get install -y --no-install-recommends \
	bash \
	bubblewrap \
	ca-certificates \
	curl \
	git \
	jq \
	openssh-client \
	procps \
	ripgrep \
	tzdata \
	&& rm -rf /var/lib/apt/lists/*

RUN groupadd -g "${GID}" ouro \
	&& useradd -m -u "${UID}" -g "${GID}" -s /bin/bash ouro \
	&& install -d -m 0700 -o "${UID}" -g "${GID}" /data /workspaces

COPY --from=builder /out/ouro /usr/local/bin/ouro

ENV OURO_HOME=/data \
	OURO_WORKSPACES=/workspaces \
	OURO_WEB_ENABLED=true \
	OURO_WEB_PORT=41340 \
	OURO_SANDBOX=container \
	TZ=UTC

VOLUME ["/data", "/workspaces"]
EXPOSE 41340

USER ouro
WORKDIR /workspaces

HEALTHCHECK --interval=15s --timeout=5s --start-period=15s --retries=3 \
	CMD ["ouro", "status", "--check"]

ENTRYPOINT ["ouro", "serve"]
