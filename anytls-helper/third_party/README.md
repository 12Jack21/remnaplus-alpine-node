# Patched library

`sing-anytls/` is [`github.com/anytls/sing-anytls`](https://github.com/anytls/sing-anytls) v0.0.13 with one change in `session/stream.go`. The reason a stream closed (`Stream.dieErr`) was written by the session's reader while a writer on the same stream read it, without any protection. It is now an atomic pointer.

`go.mod` points to this copy. When a newer release contains a fix, remove the `replace` line and this folder, then run the race tests of the [helper](../README.md#test).
