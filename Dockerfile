FROM golang:1.27.4-alpine3.24 AS build

WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/utakata .

FROM alpine:3.24

RUN mkdir -m 0700 /data && chown 10001:10001 /data
COPY --from=build /out/utakata /usr/local/bin/utakata
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /usr/local/go/LICENSE /usr/share/licenses/go/LICENSE
COPY --from=build /src/LICENSE /usr/share/licenses/utakata/LICENSE

ENV LISTEN_ADDR=:8080 \
    STORAGE_ROOT=/data
EXPOSE 8080
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/utakata"]
