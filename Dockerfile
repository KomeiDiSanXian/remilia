FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata

RUN addgroup -S remilia && adduser -S remilia -G remilia

WORKDIR /app
# dockers_v2 的构建上下文按平台分目录（linux/amd64/remilia 等）。
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/remilia /app/remilia

RUN mkdir -p /app/data && chown -R remilia:remilia /app

USER remilia

VOLUME ["/app/data"]

# OneBot/Telegram/Milky/Satori 等入站端口按配置；admin API/metrics 默认 8090。
EXPOSE 8080
EXPOSE 8090

ENTRYPOINT ["/app/remilia"]
CMD ["--config=/app/config.v2.yaml"]
