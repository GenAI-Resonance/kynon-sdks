#!/bin/sh
# run a command in the SDK's dev container: Python 3.12 with the pinned dev venv (.venv, Linux; never used on the host)
exec docker run --rm --label daa.scratch=true -v "$PWD":/w -w /w -e PYTHONPATH=/w/src python:3.12-slim /w/.venv/bin/"$@"
