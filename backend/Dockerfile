FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/reconcile ./cmd/reconcile

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/server /server
# One reconciliation pass by hand: `make reconcile` (docker compose exec backend /reconcile).
COPY --from=build /out/reconcile /reconcile
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/server"]
