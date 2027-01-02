# syntax=docker/dockerfile:1
FROM --platform=linux/arm64 busybox:musl AS busybox-arm64

FROM golang:1-alpine AS build
RUN apk add --no-cache cpio curl tar xz
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /server ./server \
 && CGO_ENABLED=0 GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o /agent ./agent
COPY --from=busybox-arm64 /bin/busybox /busybox-arm64
RUN sh ./build-boot.sh /agent /busybox-arm64 /boot && sh rescue/build.sh /boot

FROM alpine:3
RUN apk add --no-cache tzdata
COPY --from=build /server /usr/local/bin/pi-flash-server
COPY --from=build /boot /boot
ENTRYPOINT ["pi-flash-server"]
