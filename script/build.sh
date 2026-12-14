#!/bin/bash

set -ex

cd ..

mkdir -p bin

go build -o bin/service ./cmd/service

go build -o bin/lb ./cmd/lb

go build -o bin/agent ./cmd/agent