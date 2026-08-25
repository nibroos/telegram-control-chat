FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bot ./cmd/bot
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bot-healthcheck ./cmd/healthcheck

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/bot /app/bot
COPY --from=build /out/bot-healthcheck /app/bot-healthcheck
USER nonroot:nonroot
EXPOSE 8090
ENTRYPOINT ["/app/bot"]
CMD ["-config", "/app/configs/config.yaml"]
