#!/usr/bin/env bash
docker rm -fv burrow-test-pgbouncer burrow-test-pg >/dev/null 2>&1 || true
docker network rm burrow-test-net >/dev/null 2>&1 || true
