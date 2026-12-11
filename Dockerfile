FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -o /bin/loomd ./cmd/loomd && \
    CGO_ENABLED=0 go build -trimpath -buildvcs=false -o /bin/loom ./cmd/loom
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /bin/loomd /bin/loom /bin/
USER 65532:65532
ENTRYPOINT ["/bin/loomd"]
