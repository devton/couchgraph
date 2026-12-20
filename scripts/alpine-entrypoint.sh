#!/bin/sh
# Entrypoint of the Alpine image (Dockerfile target `alpine`, tags ending in -alpine).
#
#   docker run IMAGE <command> [flags]   runs `couchgraph <command> [flags]`, as the distroless image does
#   docker run IMAGE                     with couchgraph.yaml in the working directory: `couchgraph serve`
#                                        without one: `couchgraph-server`, one database from environment
#                                        variables only (COUCHDB_URL, COUCHDB_USER, COUCHDB_PASSWORD,
#                                        COUCHDB_DATABASE, JWT_SECRET...), the core API at /query
#
# The last case is for hosts that run an image with environment variables and nothing else (no files, no command).
set -e
if [ "$#" -gt 0 ]; then
  exec /couchgraph "$@"
fi
if [ -f couchgraph.yaml ]; then
  exec /couchgraph serve
fi
exec /couchgraph-server
