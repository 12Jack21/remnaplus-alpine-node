# Embedded AnyTLS helper

`scripts/build-release-assets.sh` builds [`anytls-helper`](../../../anytls-helper/README.md) for each architecture and embeds it from here with a Go build overlay, so both programs always belong together. The binary itself is never in this folder.

A plain `go build` works without it: the node then reports no helper, and the panel gives it no AnyTLS inbounds.
