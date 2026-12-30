# go-tpc (the TPC-C benchmark) and the transaction checker of this directory.
FROM golang:1.27.5-alpine AS build
RUN go install github.com/pingcap/go-tpc/cmd/go-tpc@v1.0.12
WORKDIR /src
COPY go.mod go.sum ./
COPY bench/compare/ledger bench/compare/ledger
RUN go build -o /go/bin/ledger ./bench/compare/ledger

FROM alpine:3
COPY --from=build /go/bin/go-tpc /go/bin/ledger /usr/local/bin/
