# SPDX-FileCopyrightText: 2026 Sayantan Santra <sayantan.santra689@gmail.com>
# SPDX-License-Identifier: GPL-3.0-only
set dotenv-required
set dotenv-load

pkgname := "self-ip"

build:
    go build -o {{ pkgname }}

reset:
    rm -f state/banManager.gob

test: reset
    go test -count=1 ./handlers

run: build
    ./{{ pkgname }}

clean:
    rm -f {{ pkgname }}
