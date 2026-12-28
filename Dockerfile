# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# All game versions on the same JVM share an image. No game downloads at build time.
ARG RUNTIME=java25
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS toolchain
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
# Keep each command, the release manifest and the Java probe independent.
COPY --exclude=cmd --exclude=charts --exclude=jvm/probe --exclude=jvm/jndiguard . .
ENV CGO_ENABLED=0 GOOS=linux
ARG TARGETARCH
ENV GOARCH=$TARGETARCH

FROM toolchain AS build
COPY cmd/qumine-agent/ cmd/qumine-agent/
ARG AGENT_VERSION=dev
RUN --network=none --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -ldflags="-s -w -X main.version=${AGENT_VERSION}" -o /out/qumine-agent ./cmd/qumine-agent

# Optional private cache. The runtime images never contain a mirror process.
FROM toolchain AS mirror-build
COPY cmd/qumine-mirror/ cmd/qumine-mirror/
RUN --network=none --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/qumine-mirror ./cmd/qumine-mirror

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS mirror
COPY --link --from=mirror-build /out/qumine-mirror /qumine-mirror
COPY --link charts/server/versions.json /opt/qumine/versions.json
USER 65532:65532
EXPOSE 8090
ENTRYPOINT ["/qumine-mirror"]
CMD ["-listen=:8090"]

FROM toolchain AS fetcher
COPY cmd/fetch-server/ cmd/fetch-server/
RUN --network=none --mount=type=cache,target=/root/.cache/go-build \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/fetch-server ./cmd/fetch-server

# Compile once for all supported JVMs. ASM is isolated from mod class loaders.
FROM --platform=$BUILDPLATFORM eclipse-temurin:25-jdk@sha256:eb239215d8ac266fa3bee3a79b24274dcfb53ce7e762d24d2147685435b1aaec AS probe
WORKDIR /probe
ADD --checksum=sha256:6f3828a215c920059a5efa2fb55c233d6c54ec5cadca99ce1b1bdd10077c7ddd https://repo.maven.apache.org/maven2/org/ow2/asm/asm/9.9.1/asm-9.9.1.jar asm.jar
COPY jvm/probe/*.java jvm/probe/build.sh ./
RUN --network=none sh build.sh && chmod 644 *.jar

# The Log4Shell guard agent. ASM and the guard stay in their own jars so the
# agent loads them in a private class loader, off the game's class path.
FROM --platform=$BUILDPLATFORM eclipse-temurin:25-jdk@sha256:eb239215d8ac266fa3bee3a79b24274dcfb53ce7e762d24d2147685435b1aaec AS jndiguard
WORKDIR /jndiguard
ADD --checksum=sha256:6f3828a215c920059a5efa2fb55c233d6c54ec5cadca99ce1b1bdd10077c7ddd https://repo.maven.apache.org/maven2/org/ow2/asm/asm/9.9.1/asm-9.9.1.jar asm.jar
ADD --checksum=sha256:0f3555096b720b820bbacab0b515589bee0200bee099bda14c561738ae837ba1 https://repo.maven.apache.org/maven2/org/ow2/asm/asm-tree/9.9.1/asm-tree-9.9.1.jar asm-tree.jar
COPY jvm/jndiguard/*.java jvm/jndiguard/build.sh ./
RUN --network=none sh build.sh && chmod 644 *.jar

# Use Chainguard's package keys and repository to assemble the target filesystem.
# No target binaries need to run, and apk stays in the build stage.
FROM --platform=$BUILDPLATFORM cgr.dev/chainguard/wolfi-base:latest@sha256:08fde33c72c0d405d41a7176291e445d12572ce9adc8fe494aa0be6e92f826a5 AS wolfi
ARG TARGETARCH
ENV APK_FLAGS="--root /rootfs --no-scripts --keys-dir /etc/apk/keys --repositories-file /etc/apk/repositories"
RUN --mount=type=cache,id=wolfi-${TARGETARCH},target=/rootfs/var/cache/apk,sharing=locked \
    set -eu; \
    case "$TARGETARCH" in amd64) arch=x86_64 ;; arm64) arch=aarch64 ;; *) exit 1 ;; esac; \
    apk $APK_FLAGS --arch "$arch" --initdb --update-cache add wolfi-baselayout \
        ca-certificates-bundle glibc-locale-posix libstdc++ zlib tzdata busybox bash; \
    mkdir -p /rootfs/etc/qumine /rootfs/data; \
    chown 10001:10001 /rootfs/data; \
    echo 'qumine:x:10001:10001::/tmp:/bin/nologin' >> /rootfs/etc/passwd; \
    echo 'qumine:x:10001:' >> /rootfs/etc/group; \
    while IFS= read -r path; do \
        if [ ! -e "/rootfs/$path" ]; then ln -s busybox "/rootfs/$path"; fi; \
    done < /rootfs/etc/busybox-paths.d/busybox; \
    test "$(cat /rootfs/etc/apk/arch)" = "$arch"

FROM wolfi AS jre-root
# Keep the regular and bold Sans, Sans Mono and Serif faces for headless Java.
# Geyser's WebRTC library needs the OpenSSL 3 ABI to serve Bedrock players.
RUN --mount=type=cache,id=wolfi-${TARGETARCH},target=/rootfs/var/cache/apk,sharing=locked \
    set -eu; \
    apk $APK_FLAGS add libfontconfig1 fontconfig-config ttf-dejavu libssl3; \
    cd /rootfs/usr/share/fonts; \
    mv ttf-dejavu /fonts; \
    mkdir ttf-dejavu; \
    for face in Sans SansMono Serif; do \
        cp "/fonts/DejaVu$face.ttf" "/fonts/DejaVu$face-Bold.ttf" ttf-dejavu/; \
    done

FROM wolfi AS native-root
# libcurl uses OpenSSL 4. Keep the OpenSSL 3 ABI for native server binaries.
RUN --mount=type=cache,id=wolfi-${TARGETARCH},target=/rootfs/var/cache/apk,sharing=locked \
    apk $APK_FLAGS add libcurl-minimal libssl3 libuuid

FROM eclipse-temurin:8-jre@sha256:cba57bb506447fab0e462a01b9ef71b511a0c5cd182c5b05834702daa23cebff AS java8
FROM eclipse-temurin:11-jre@sha256:018cce17ccb96115bcdaa2d6d463d776a9342801825f5e60fe55d8adbed3eb95 AS java11
FROM eclipse-temurin:17-jre@sha256:7b3f930567d8ba7b2abb76dda6a57a4ee8d626e561358e59913dd10a86284acf AS java17
FROM eclipse-temurin:21-jre@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b AS java21
FROM eclipse-temurin:25-jre@sha256:daac5882d913911e9e6a8636545b89fa774963a97a2f18f57825d288246ff15a AS java25

FROM scratch AS runtime
ENV HOME=/tmp LANG=C.UTF-8
USER 10001:10001

FROM runtime AS jre
COPY --from=jre-root /rootfs/ /
ENV JAVA_HOME=/opt/java/openjdk PATH=/opt/java/openjdk/bin:$PATH
COPY --link --from=probe /probe/*.jar /opt/qumine/probe/
COPY --link jvm/probe/ASM-LICENSE /opt/qumine/probe/ASM-LICENSE
COPY --link --from=jndiguard /jndiguard/agent.jar /jndiguard/guard.jar /jndiguard/asm.jar /jndiguard/asm-tree.jar /opt/qumine/jndiguard/
COPY --link jvm/jndiguard/ASM-LICENSE /opt/qumine/jndiguard/ASM-LICENSE

# Keep all JRE modules and the default class-data archives. Large heaps
# without compressed pointers can start without the alternate archives.
FROM jre AS runtime-java8
ENV JAVA_VERSION=8
COPY --link --from=java8 /opt/java/openjdk/ /opt/java/openjdk/

FROM jre AS runtime-java11
ENV JAVA_VERSION=11
COPY --link --from=java11 /opt/java/openjdk/ /opt/java/openjdk/

FROM jre AS runtime-java17
ENV JAVA_VERSION=17
COPY --link --from=java17 --exclude=lib/server/classes_nocoops*.jsa /opt/java/openjdk/ /opt/java/openjdk/

FROM jre AS runtime-java21
ENV JAVA_VERSION=21
COPY --link --from=java21 --exclude=lib/server/classes_nocoops*.jsa /opt/java/openjdk/ /opt/java/openjdk/

FROM jre AS runtime-java25
ENV JAVA_VERSION=25
COPY --link --from=java25 --exclude=lib/server/classes_nocoops*.jsa /opt/java/openjdk/ /opt/java/openjdk/

FROM runtime AS runtime-native
COPY --from=native-root /rootfs/ /
EXPOSE 19132/tcp 19132/udp

FROM runtime-${RUNTIME} AS base
ARG RUNTIME
ENV QUMINE_RUNTIME=$RUNTIME
WORKDIR /data

# Used only to record a new release pin. Never starts a game.
FROM base AS locker
COPY --link --from=fetcher /out/fetch-server /usr/local/bin/fetch-server
ENTRYPOINT ["/usr/local/bin/fetch-server", "lock"]

FROM base
LABEL org.opencontainers.image.source="https://github.com/qumine/server"
COPY --link charts/server/versions.json /opt/qumine/versions.json
COPY --link --from=build /out/qumine-agent /usr/local/bin/qumine-agent
EXPOSE 25565/tcp 8080/tcp
ENTRYPOINT ["/usr/local/bin/qumine-agent"]
CMD ["run"]
