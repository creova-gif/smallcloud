# Production CP image: compiled smallcloud-cp binary.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/smallcloud-cp ./cli/cmd/smallcloud-cp

FROM alpine:3.21
RUN apk add --no-cache ca-certificates wget
COPY --from=build /out/smallcloud-cp /usr/local/bin/smallcloud-cp
ENTRYPOINT ["smallcloud-cp"]
