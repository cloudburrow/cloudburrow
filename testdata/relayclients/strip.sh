#!/bin/sh
# Drops every variable that would point a Google client away from
# googleapis.com (CloudBurrow's injected *_EMULATOR_HOST and CLOUDBURROW_*),
# so the client runs as it would on Google Cloud (#2689), then runs "$@".
for v in $(env | sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' | grep -E '_EMULATOR_HOST$|^CLOUDBURROW_'); do
  unset "$v"
done
exec "$@"
