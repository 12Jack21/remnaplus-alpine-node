# anytls-helper

A small AnyTLS server that runs beside a node's Xray. It checks the login and hands every stream to Xray over a local socket, as VLESS with the app's real address. Routing, blocking, quotas and logs stay in Xray.

```text
app ── AnyTLS over TLS or REALITY ──> anytls-helper ── VLESS + PROXY v2, "@…" socket ──> Xray ──> internet
```

Both node types build it from here. The native node embeds it (`internal/anytls`). It is its own Go module, so its `sagernet/sing` version cannot change the native node's.

## Rules

- A user's AnyTLS password is their VLESS UUID, in lower case. If two users share one, both are refused and counted.
- The helper sends nothing to a socket that does not belong to Xray's user.
- One broken inbound never stops the others. A bad new certificate leaves the old one in place.
- A user or certificate change closes only the connections of removed or changed users.
- Apps are offered `http/1.1` only. A server that agrees to HTTP/2 must speak first, and AnyTLS apps do not expect that.
- A REALITY inbound has no certificate and no decoy page. A visitor without the key is connected to the borrowed website. An app with the key but a wrong password is cut off and counted.
- With `-with-parent` the helper ends when the program that started it ends.
- The version ends in what this helper can do, for example `3f2a9c…+reality`. The panel asks for it before it assigns such an inbound.
- UDP packets above 8,192 bytes are dropped, because Xray would end the whole connection.
- Logs and status contain no UUIDs, keys or visited addresses.

## Files

| File | Content |
|---|---|
| `state.go` | The state the node agent sends: inbounds, certificates, users |
| `server.go` | Ports, login, sessions, live changes, status |
| `reality.go` | REALITY settings and handshake |
| `relay.go` | AnyTLS streams and UDP to VLESS and back |
| `pacer.go` | Collects small pieces during bulk transfers, which saves CPU. The wait follows the speed, at most 4 ms |
| `proxyproto.go`, `peer_*.go` | Real address, check of the socket's owner |
| `decoy.go` | The website a visitor without a login sees |
| `third_party/` | `sing-anytls` v0.0.13 with one fix |
| `main.go` | Flags and the control socket (`GET /status`, `PUT /state`) |

## Test

The tests need Linux. Run them on capped `bero`:

```bash
go vet ./... && go test ./...
go test -race ./...
```

After a change to `pacer.go`, `relay.go` or `recordWriter`, also compare the cost with [`check_anytls_performance.sh`](../../deploy/tests/anytls-performance/README.md).

`TestLargeDownload` also guards the fix in our [copy of `sing-anytls`](third_party/README.md): run it with `-race`.

## License

AGPL-3.0-only, like the rest of `remnanode-go/`. It uses [`sing-anytls`](https://github.com/anytls/sing-anytls) and [`sing`](https://github.com/SagerNet/sing), both GPL-3.0-or-later, and [`reality`](https://github.com/XTLS/REALITY), MPL-2.0.
