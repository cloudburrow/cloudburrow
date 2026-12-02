`make spanner-binaries` (scripts/spanner-emulator-binaries.sh) writes, and the
release's `spanner-emulator` jobs download from the GitHub release
`third_party/spanner-emulator/prebuilt.json` pins (#2332),
`spanner-emulator-<version>-linux-amd64.tar.gz` and
`spanner-emulator-<version>-linux-arm64.tar.gz` here: Google's Cloud Spanner
emulator built from source with the patches in `third_party/spanner-emulator`
(#2029), and the CLI embeds them. `<version>` is `internal/spannerimage.Version`,
so a CLI ignores an archive built from other patches. They are build outputs
and are not committed. `make build` fetches the pinned one for the Docker
server's architecture (`make spanner-emulator`, scripts/spanner-emulator-ensure.sh,
#2392), or fails naming `sh scripts/spanner-emulator-fetch.sh -arch <arch> -repo
cloudburrow/cloudburrow`. Without one for the cluster's architecture, `up` runs
Google's prebuilt image, warns what it gets wrong, and `cloudburrow status` and the
console's Instance page say the emulator is stock.
