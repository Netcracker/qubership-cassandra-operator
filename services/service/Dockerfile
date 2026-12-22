FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25 AS builder

ENV GOSUMDB=off GOPRIVATE=github.com/Netcracker

RUN apk add --no-cache git
RUN --mount=type=secret,id=GH_ACCESS_TOKEN \
    git config --global url."https://$(cat /run/secrets/GH_ACCESS_TOKEN)@github.com/".insteadOf "https://github.com/"

COPY . /workspace

WORKDIR /workspace
RUN go mod tidy

# Build
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o ./build/_output/bin/cassandra-services \
    -gcflags all=-trimpath=${GOPATH} -asmflags all=-trimpath=${GOPATH} ./main.go

RUN mkdir -p deployments/charts/cassandra-services && \
    gzip -f -c ./charts/helm/cassandra-services/monitoring/grafana-dashboard.json > ./charts/helm/cassandra-services/monitoring/grafana-dashboard.json.gz && \
    cp -R ./charts/helm/cassandra-services/* deployments/charts/cassandra-services/ && \
    cp ./charts/helm/cassandra-services/deployment-configuration.json deployments/deployment-configuration.json

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

ENV OPERATOR=/usr/local/bin/cassandra-services \
    USER_UID=1001 \
    USER_NAME=cassandra-services

RUN echo "https://dl-cdn.alpinelinux.org/alpine/edge/main" > /etc/apk/repositories  \
    && echo "https://dl-cdn.alpinelinux.org/alpine/edge/community" >> /etc/apk/repositories \
    && apk add --update --upgrade --no-cache \
        openssl curl ssl_client busybox busybox-binsh

COPY --from=builder /workspace/build/_output/bin/cassandra-services ${OPERATOR}
COPY build/bin /usr/local/bin
# COPY sf-class2-root.crt /usr

RUN chmod +x /usr/local/bin/entrypoint
RUN  chmod +x /usr/local/bin/user_setup && /usr/local/bin/user_setup

ENTRYPOINT ["/usr/local/bin/entrypoint"]

USER ${USER_UID}
