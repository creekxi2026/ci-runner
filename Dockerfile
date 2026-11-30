FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY cmd ./cmd
COPY internal ./internal
ARG SOURCE_REVISION
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.imageRevision=${SOURCE_REVISION}" -o /controller . \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /ci-helper ./cmd/ci-helper

FROM debian:bookworm-slim@sha256:3783cc01769c7b2b1b83a5c5ad96c815348e28ed7da68e2e3687004faa906251 AS controller
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /controller /controller
ENTRYPOINT ["/controller"]

FROM docker.io/library/node:26.13.1-bookworm-slim@sha256:0042e17d232a87a2cd485be1da7900fca4d10a4ad11b29e9285da1d2e54798c9 AS node
FROM ubuntu:24.04@sha256:534baea6a22c03a63003dbc8dbe78fe34bc0d7e595d9a9dc9834884ff530eb55 AS runner
ENV DEBIAN_FRONTEND=noninteractive
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
RUN rm -f /etc/apt/sources.list /etc/apt/sources.list.d/*.sources /etc/apt/sources.list.d/*.list \
 && printf '%s\n' \
 'deb [signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://ports.ubuntu.com/ubuntu-ports/ noble main universe' \
 'deb [signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://ports.ubuntu.com/ubuntu-ports/ noble-updates main universe' \
 'deb [signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] https://ports.ubuntu.com/ubuntu-ports/ noble-security main universe' > /etc/apt/sources.list \
 && apt-get -o Acquire::Retries=5 -o Acquire::https::Timeout=60 -o Acquire::http::Timeout=60 update \
 && apt-get -o Acquire::Retries=5 -o Acquire::https::Timeout=60 -o Acquire::http::Timeout=60 install -y --no-install-recommends ca-certificates curl git jq lsb-release python3 python3-venv python3-pip iptables libicu74 libssl3t64 libkrb5-3 zlib1g build-essential gh rsync \
 && install -d /usr/share/postgresql-common/pgdg \
 && curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc -o /usr/share/postgresql-common/pgdg/apt.postgresql.org.asc \
 && printf '%s  %s\n' 0144068502a1eddd2a0280ede10ef607d1ec592ce819940991203941564e8e76 /usr/share/postgresql-common/pgdg/apt.postgresql.org.asc | sha256sum -c - \
 && printf '%s\n' \
 'deb [signed-by=/usr/share/postgresql-common/pgdg/apt.postgresql.org.asc] https://apt.postgresql.org/pub/repos/apt/ noble-pgdg main' > /etc/apt/sources.list.d/pgdg.list \
 && apt-get -o Acquire::Retries=5 -o Acquire::https::Timeout=60 -o Acquire::http::Timeout=60 update -o Dir::Etc::sourcelist="sources.list.d/pgdg.list" -o Dir::Etc::sourceparts="-" -o APT::Get::List-Cleanup="0" \
 && apt-get -o Acquire::Retries=5 -o Acquire::https::Timeout=60 -o Acquire::http::Timeout=60 install -y --no-install-recommends postgresql-17 postgresql-client-17 \
 && pg_dropcluster 17 main \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -m -u 1001 -s /bin/bash runner
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
WORKDIR /opt/actions-runner
RUN curl -fsSL https://github.com/actions/runner/releases/download/v2.337.0/actions-runner-linux-arm64-2.337.0.tar.gz -o /runner.tar.gz \
 && printf '%s  %s\n' 9b1dc70626422526e3c94767cf024896beb15da5342a3f4819bf2feac13e0393 /runner.tar.gz | sha256sum -c - \
 && tar -xzf /runner.tar.gz && rm /runner.tar.gz && chown -R runner:runner /home/runner /opt/actions-runner
COPY --from=build /usr/local/go /opt/go
ENV PATH="/opt/go/bin:/usr/lib/postgresql/17/bin:${PATH}"
ENV GOPROXY=https://goproxy.cn GOSUMDB=sum.golang.org
COPY --from=build /ci-helper /opt/ci/ci-helper
COPY firewall.sh runner.sh toolcache-init.sh cache-env.sh cache-toolcache-init.sh /opt/ci/
RUN chmod 755 /opt/ci/*.sh /opt/ci/ci-helper
WORKDIR /home/runner
USER runner
CMD ["/opt/ci/runner.sh"]
