# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# All game versions on the same JVM share an image. No game downloads at build time.
ARG RUNTIME=java25
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS toolchain
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

FROM toolchain AS build
ARG TARGETARCH
ARG AGENT_VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${AGENT_VERSION}" -o /out/qumine-agent ./cmd/qumine-agent

# Optional private cache. The runtime images never contain a mirror process.
FROM toolchain AS mirror-build
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/qumine-mirror ./cmd/qumine-mirror

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS mirror
COPY --from=mirror-build /out/qumine-mirror /qumine-mirror
COPY charts/server/versions.json /opt/qumine/versions.json
USER 65532:65532
EXPOSE 8090
ENTRYPOINT ["/qumine-mirror"]
CMD ["-listen=:8090"]

FROM toolchain AS fetcher
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/fetch-server ./cmd/fetch-server

# Compile once for all supported JVMs. ASM is isolated from mod class loaders.
FROM --platform=$BUILDPLATFORM eclipse-temurin:25-jdk@sha256:eb239215d8ac266fa3bee3a79b24274dcfb53ce7e762d24d2147685435b1aaec AS probe
WORKDIR /probe
ADD --checksum=sha256:6f3828a215c920059a5efa2fb55c233d6c54ec5cadca99ce1b1bdd10077c7ddd https://repo.maven.apache.org/maven2/org/ow2/asm/asm/9.9.1/asm-9.9.1.jar asm.jar
COPY jvm/probe/*.java jvm/probe/build.sh ./
RUN sh build.sh && chmod 644 *.jar

FROM eclipse-temurin:8-jre@sha256:cba57bb506447fab0e462a01b9ef71b511a0c5cd182c5b05834702daa23cebff AS java8
FROM eclipse-temurin:11-jre@sha256:018cce17ccb96115bcdaa2d6d463d776a9342801825f5e60fe55d8adbed3eb95 AS java11
FROM eclipse-temurin:17-jre@sha256:7b3f930567d8ba7b2abb76dda6a57a4ee8d626e561358e59913dd10a86284acf AS java17
FROM eclipse-temurin:21-jre@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b AS java21
FROM eclipse-temurin:25-jre@sha256:daac5882d913911e9e6a8636545b89fa774963a97a2f18f57825d288246ff15a AS java25
FROM ubuntu:24.04@sha256:b70dd3c4c01054b2d52f59986b17a9b070612a0a8eee1bc8a8dde885bd120e18 AS native
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libcurl4t64 && rm -rf /var/lib/apt/lists/*
EXPOSE 19132/tcp 19132/udp

FROM ${RUNTIME} AS base
ARG RUNTIME
ENV QUMINE_RUNTIME=$RUNTIME
RUN groupadd --gid 10001 qumine \
 && useradd --uid 10001 --gid 10001 --home-dir /tmp --no-create-home --shell /usr/sbin/nologin qumine \
 && mkdir -p /data /etc/qumine \
 && chown 10001:10001 /data
WORKDIR /data
USER 10001:10001

# Used only to record a new release pin. Never starts a game.
FROM base AS locker
COPY --from=fetcher /out/fetch-server /usr/local/bin/fetch-server
ENTRYPOINT ["/usr/local/bin/fetch-server", "lock"]

FROM base
LABEL org.opencontainers.image.source="https://github.com/qumine/server"
COPY --from=probe /probe/*.jar /opt/qumine/probe/
COPY jvm/probe/ASM-LICENSE /opt/qumine/probe/ASM-LICENSE
COPY charts/server/versions.json /opt/qumine/versions.json
COPY --from=build /out/qumine-agent /usr/local/bin/qumine-agent
EXPOSE 25565/tcp 8080/tcp
ENTRYPOINT ["/usr/local/bin/qumine-agent"]
CMD ["run"]
