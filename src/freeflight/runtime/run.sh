#!/usr/bin/env bash
# Freeflight runner for a session directory holding src/ (container mode): start once; source edits never restart it.
H="${FREEFLIGHT_SESSION:-/freeflight}"
cd "$H" || exit 2
mkdir -p log .state
exec python3 src/agent.py 2>> log/stderr.log
