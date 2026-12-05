#!/bin/sh
# run a command in the Go toolchain container (golang:1.23.12-alpine, the official image, pinned); the module cache is a named volume
exec docker run --rm --label daa.scratch=true -v "$PWD":/w -v kynon-sdks-gocache:/root/go -w /w golang:1.23.12-alpine "$@"
