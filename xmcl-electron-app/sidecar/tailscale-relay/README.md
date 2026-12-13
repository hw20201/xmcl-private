# XMCL Tailscale relay

This executable is the launcher-managed TCP bridge for a private Minecraft Java
server. It embeds the official [`tailscale.com/tsnet`](https://tailscale.com/docs/features/tsnet)
library and joins the tailnet as its own device. It uses a userspace network
stack; it does not require a system VPN interface or a separate Tailscale
installation on the client.

```text
Minecraft Java -> 127.0.0.1:<allocated port> -> XMCL relay -> tailnet server
```

The remote Minecraft server must already be reachable through Tailscale. Browser
sign-in and permission to reach the server are still required unless the user
provides a one-time Tailscale auth key during enrollment. The key is sent over the
launcher-to-helper stdin pipe, is not stored by XMCL, and is used only when the
local tsnet identity is first created; an existing identity is reused and ignores
a newly supplied key. A key does not bypass access to Tailscale's coordination
services. The device is enrolled under the identity that created the key, so
issue a separate one-off key per device and restrict that identity's network
policy to only the resources those devices should reach. Device approval when
enabled and permission to reach the server are still required. This is a TCP
bridge, not a public game tunnel or a UDP voice-chat proxy.

## Launcher integration

The instance's pinned-server settings open the private-line dialog. The Electron
main process validates the target, starts one relay, opens the trusted Tailscale
sign-in URL if needed, and launches Minecraft against the allocated loopback port.
The relay's node identity is stored under the launcher's per-user
`tailscale-relay` directory so subsequent launches can reuse enrollment.

Stopping the private line or quitting the launcher terminates the relay. A new
relay waits for its predecessor to exit before accessing the same state
directory. The launcher enforces a five-minute startup timeout and escalates
process termination after two seconds.

`ready` means that the node is up and the local listener is ready. The destination
is dialed only when a local client connects. A destination failure reports
`connection_error`; it does not terminate the whole relay. No additional target
preflight connection is made.

## Build and local checks

Use the Go version specified in `go.mod` (currently 1.26.4). From this directory:

```sh
go test -race ./...
go test -run '^$' -bench BenchmarkRelay -benchmem
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' -o xmcl-tailscale-relay .
```

For Windows, add `.exe` to the output name and set `GOOS=windows GOARCH=amd64`.
The launcher's shared build function also supports Linux and macOS targets.
`pnpm dev:main` compiles the local relay once before starting its main-process
watcher. Restart that task after changing Go code.

A manual run accepts the same arguments used by Electron:

```sh
./xmcl-tailscale-relay --target-host 100.64.0.10 --target-port 25565 --state-dir /absolute/private/test-state
```

Replace the example host with an authorized server. Stdout contains one JSON
object per line; stderr may contain library diagnostics. Do not publish real
sign-in URLs or the state directory. The accepted target hosts are Tailscale
IPv4, Tailscale IPv6, and fully qualified `.ts.net` names. Arbitrary Internet
hosts, subnet-router destinations, and bare MagicDNS names are outside this
prototype's target policy.

Events understood by the launcher:

| Type | Meaning |
| --- | --- |
| `auth_required` with `url` | Ask the user to sign in using the trusted URL. |
| `ready` with `port` | Local listener and Tailscale node are ready. |
| `connection_error` with `message` | One destination connection failed; the relay remains available. |
| `error` with `message` | Startup or service failure; the process exits unsuccessfully. |

## Reuse decision, reviewed 2026-12-03

The repository already used official `tsnet` before this review. Keep that
implementation and maintain a small launcher-specific wrapper. No source from the
projects below was copied, and no new proxy dependency was added.

| Candidate | What matches | Integration cost or limitation |
| --- | --- | --- |
| [megumiss/tsnet-forwarder](https://github.com/megumiss/tsnet-forwarder/tree/0f408a26ab2af913d296060812ddad5c236b1b4f) | Embeddable loopback TCP forwarding with `tsnet`; Apache-2.0 license file. | `Configure` requires an auth key for first enrollment; its cancellation and copy lifecycle would still need adaptation. It pins Tailscale 1.80.3, whereas this relay uses 1.100.0. |
| [Marker284/tailmod](https://github.com/Marker284/tailmod) | Minecraft, browser enrollment, local TCP proxy, plus peer discovery and UDP features. | A Fabric mod for Minecraft 26.1.2 using JNA/CGo native libraries, not a version-independent launcher component. README declares MIT, but the inspected repository root has no standalone license text. |
| [ge9/ts-proxy](https://github.com/ge9/ts-proxy/tree/569266af48a5939ce9d95cc7fd080f05b2459e86) | Userspace Tailscale TCP/UDP/SOCKS proxy with desktop binaries. | Broad proxy interface without the launcher's JSON lifecycle protocol. No explicit license file found in the inspected root; the inspected module requires Go 1.27.4. |
| [pipelabs/ts-proxy](https://github.com/pipelabs/ts-proxy/tree/8855e3b2529fc3190b23698e5e1858e04f8376db) | Self-contained `tsnet` TCP forwarder with browser enrollment. | Starts both local and tailnet listeners for each mapping, accepts subnet routes by default, and uses environment mappings rather than allocated-port JSON events. No explicit license file found in the inspected root. |

Other game-network projects solve a different deployment problem:

- [EasyTier](https://easytier.cn/en/guide/network/no-root.html) can forward TCP
  without TUN/root, but both ends need an EasyTier network or a gateway. Its
  [port-forward targets](https://easytier.cn/en/guide/network/port-forward.html)
  are EasyTier virtual IPs, not existing Tailscale devices. It is LGPL-3.0 licensed.
- [bore](https://github.com/ekzhang/bore) is an MIT-licensed TCP tunnel from a
  local service to a separate public server. It does not join a tailnet, and its
  optional shared-secret handshake does not encrypt the forwarded stream.
- [playit](https://playit.gg/) supports Minecraft Java by exposing a server
  through the playit network. It uses a different agent registration and relay
  service; it is a possible future public-server route, not a drop-in tailnet
  component. The inspected agent core declares BSD-2-Clause.

The official library owns Tailscale authentication, encryption, NAT traversal,
and path selection. XMCL owns the loopback listener, copying, lifecycle, and UI
integration. Tailscale is BSD-3-Clause licensed; retain its notice and applicable
dependency notices when distributing binaries. The XMCL repository license is
unchanged. A public repository or a README license label alone is insufficient
to assume all redistribution terms have been supplied.

## Packaging and validation limits

A complete Electron package must include the executable under
`resources/tailscale-relay`. The current ASAR-only update/install path does not
carry this executable. Use the dedicated `private-relay.yml` workflow in the
private repository, or build natively with `XMCL_PRIVATE_BUILD=1` and the normal
full-build command after building the renderer. Its Windows x64 NSIS/ZIP and
Linux packages include the relay, license notices, and a private-distribution
marker. The marker disables official update discovery and rejects cached
ASAR/full updates: install the next complete package from the private repository.
The ordinary upstream release workflow remains outside this private path.

`node scripts/verify-private-package.mjs` checks the complete unpacked app and
records package hashes. On Linux, `XMCL_PRIVATE_TARGETS=tar.xz` selects only the
portable archive when native installer tools are unavailable. Preview Windows
installers are unsigned and are not Microsoft Store packages.

The regression suite covers cancellation, connection failures, half-close,
shutdown, and copying. Local benchmarks demonstrate reduced copy-buffer
allocation; they do not establish lower tailnet or game latency. Real Tailscale
sign-in, destination access, Minecraft login, direct/DERP latency, and native
Windows/macOS behavior require separate end-to-end validation.
