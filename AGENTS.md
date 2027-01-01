# AGENTS.md

`shard` is a single-node sandbox manager. One binary runs isolated sandboxes on
a Linux host with or without hardware virtualization, or on an Apple silicon
Mac, and gives them the same lifecycle verbs. By default it drives Firecracker
where `/dev/kvm` opens, gVisor on any other Linux host, and vz on a Mac.
`--provider` also picks Sysbox, for Docker inside the sandbox, or bare runc.
Sysbox has no pause, resume or fork and is single-tenant, because its sandboxes
share one host uid range and the host kernel; `docs/provider.md` has the matrix.

`CLAUDE.md` is a symlink to this file. Edit this file, never the symlink. A
Windows checkout needs `core.symlinks=true`.

Status: pre-alpha. `SHARD-nn` refers to the task list, which lives outside this
repository.

## Commands

```
make build                   build ./cmd/shard into bin/shard
make build-linux             cross-compile for the box (GOOS=linux GOARCH=amd64)
make build-shard-init        build ./cmd/shard-init into bin/shard-init (static, CGO_ENABLED=0)
make build-shard-init-linux  cross-compile the supervisor for the box
make build-shard-vz-shim     build and ad-hoc sign the VM shim into pkg/vzshim/shim, where the daemon embeds it (darwin only)
make build-shard-vz-init     build the guest shard-init for this Mac's arch (linux, static) into pkg/vzshim/shim, where the daemon embeds it
make build-darwin            the shim and the guest init, then ./cmd/shard with cgo for this Mac, into bin/shard-darwin-<arch>
make test                    unit tests; must stay green on macOS
make test-integration        integration tests, on this host; Linux box only, needs root
make itest                   integration tests for ITEST_PKG, on the devbox
make e2e                     the whole lifecycle on this host, as root, over a daemon it starts (SHARD-17)
make devbox-e2e              the same script, on the devbox; PROVIDER=sysbox or PROVIDER=runc picks the substrate (SHARD-90, SHARD-224)
make e2e-firecracker         the lifecycle on Firecracker, on this host; on demand only, needs /dev/kvm on bare metal, never in CI (SHARD-268)
make devbox-demo             record scripts/demo.sh on the devbox into docs/demo.cast (SHARD-36)
make kernel ARCH=arm64       build the guest kernel for one arch in Docker, into bin/kernel (SHARD-232)
make kernel-reproducible     the same twice, and fail if the two hashes differ
make lint                    golangci-lint (v2: brew install golangci-lint)
make lint-fix                apply the fixes golangci-lint can make
make fmt                     apply formatting
make check                   the same gates as CI; must pass before every commit
make vuln                    govulncheck
make openapi                 write docs/openapi.json and the REST API reference pages from the routes; make test fails while either differs (SHARD-489, SHARD-714)
make cli-docs                write the site's CLI reference pages from cli/help.go; make test fails while they differ (SHARD-713)
make sdk-ts                  regenerate the TypeScript SDK's private types from docs/openapi.json
make sdk-ts-check            the TypeScript SDK's drift check, typecheck, unit tests and build; needs Node 22
make sdk-py                  generate the Python SDK's private client from docs/openapi.json, and its sync twins (SHARD-492)
make sdk-py-check            the Python SDK's lint, types, generated-code check and unit tests; needs uv
make sdk-gate                both SDKs against one daemon at SHARD_REMOTE, every release check by name; needs Node 22 and uv (SHARD-493)
```

## Layout

Code goes in one of three buckets. `cmd/` and `cli/` belong to none of them.

- **`models/`** domain structs. No behavior, no I/O.
- **`pkg/`** thin drivers over external things. Mechanism, no domain policy.
- **`services/`** business logic. Owns the rules.

Create a package when the ticket that needs it lands, not before. The tree below
is the shape to grow into, not a checklist to build up front.

```
cmd/shard/                 main only, thin: wire dependencies and exit
cmd/shard-init/            the guest supervisor, PID 1 in every sandbox
cmd/shard-vz-shim/         holds one Virtualization.framework VM, darwin only
cmd/shard-openapi/         writes the spec of the public routes into docs/openapi.json
cmd/shard-apidocs/         writes the REST API reference pages of the site from the public route spec
cmd/shard-clidocs/         writes the site's CLI reference pages from the help
cli/                       command definitions and flag parsing

models/                    Sandbox, states, Provider, Capabilities, Policy

pkg/runsc/                 the runsc binary
pkg/runc/                  the runc command line, which sysbox-runc shares
pkg/firecracker/           the firecracker binary and its API socket
pkg/registry/              OCI registry transport
pkg/netns/                 netns, veth, bridge, NAT rules
pkg/conntrack/             the kernel's connection tracking table, over netlink
pkg/store/                 atomic file write, the daemon singleton lock
pkg/proxy/                 intercepting HTTP and TLS proxy
pkg/sshproxy/              the ssh server and client that log in for a sandbox and relay its session
pkg/tunnel/                the WireGuard and Tailscale connections, in user space, and the forwarder into them
pkg/reflink/               one clone by reference, and whether a directory's filesystem does it
pkg/xfs/                   mkfs.xfs, the loop mount and the fstab line of one image
pkg/size/                  the size a flag takes, read and written in whole MiB
pkg/vz/                    the Virtualization.framework driver: the shim protocol, its client and its server
pkg/vzshim/                the shim binary embedded in the daemon, installed and ad-hoc signed on first use
pkg/term/                  the terminal prompts and the live checklist shard setup draws

services/sandbox/          the orchestrator: the lifecycle verbs the daemon serves
services/image/            pull, unpack, cache policy
services/bundle/           build the OCI bundle from an image config
services/sandboxstate/     the sandbox record repository
services/broker/           the proxy director: judge a request, put the secret value in
services/egress/           compile and apply policy
services/secret/           grants and destination binding
services/sshkey/           the stored ssh keys and the servers each one may log in to
services/vpn/              the stored vpns and the tunnel the daemon keeps open for each
services/datadir/          the root on a reflink filesystem: probe, provision the image, or refuse
services/daemon/           shard daemon: the wiring of every layer, and the background work
services/api/              the REST handlers the daemon serves over its unix socket
services/apiref/           renders the spec as the site's REST API reference, one page per tag
services/client/           the typed client of that API, which the thin CLI verbs call
services/sandboxtoken/     the tokens made over the API, each limited to given sandboxes
services/serve/            the TCP front: a bearer token, and the bytes onto that socket
services/setup/            shard setup: inspect this host, install a provider and the daemon, or save a remote
services/provider/gvisor/       implements models.Provider on gVisor
services/provider/sysbox/       implements models.Provider on Sysbox
services/provider/runc/         implements models.Provider on bare runc
services/provider/firecracker/  implements models.Provider on Firecracker
services/provider/vzvm/         implements models.Provider on Virtualization.framework
services/provider/conformance/  the test suite every substrate must pass

packaging/systemd/         the unit for the daemon, and the one for the TCP front
packaging/launchd/         the LaunchDaemon for the native Mac daemon
packaging/kernel/          the guest kernel build: pinned image, config per arch, release tag helper
services/kernel/           the guest kernel fetch: release URL, checksum, the dev override
third_party/vz/            Code-Hex/vz as upstream wrote it, bar the patches its UPSTREAM file names
third_party/crypto/        golang.org/x/crypto, kept the same way
sdks/typescript/           useshards, the TypeScript SDK over the daemon's API
sdks/python/               the useshards Python SDK: an async client, and the sync one generated from it
sdks/suite/                the check names every SDK's live suite runs, so the SDKs stay alike
docs/
website/                   useshards.com: Astro + Starlight, landing at /, docs at /docs, outside the Go module
```

### Rules

- **`pkg/` never imports `models/`.** If a driver needs a domain type, it is not
  a driver and it belongs in `services/`. `depguard` enforces this in CI.
- **Dependencies point one way: `cli` to `services` to `pkg`.** `models` sits
  under all of them.
- **`cli/` imports `services/client`, `pkg/pty`, `pkg/size`, `pkg/term`, `pkg/vzshim`, `models`, the
  request types in `services/sandbox`, and `services/daemon`, `services/serve` and
  `services/setup` for the three verbs that are a process rather than a client.
  Nothing else.** A verb holds no
  store and no provider: it asks the socket.
  `depguard` enforces the allow list in CI.
- **`models/` is one package with several files, and it is a leaf.** It imports
  nothing else in the module. Splitting it per concern creates import cycles.
- **The `Provider` interface lives in `models/`.** Every provider implementation
  and `cli` need it, so it does not live at a single consumer. Do not move it.
- **`services/provider/` holds no Go code of its own.** It is a parent directory
  only, so the substrates stay siblings. `conformance/` is the one sibling that
  is not a substrate: it is the suite they both import from their own tests.
- **Name a `pkg` after the thing it drives, and a provider after the substrate.**
  So `pkg/runsc` drives the binary, `services/provider/gvisor` is the substrate.
  `pkg/firecracker` and `services/provider/firecracker` therefore collide: a file
  importing both must alias the driver, as `fcapi`. `pkg/runc` and
  `services/provider/runc` collide the same way, and the driver's alias is `runccli`.
- The module stays at `v0`. Expect the `Provider` interface to change as each
  substrate lands.

## Platform

**Nothing that calls `runsc`, netns or KVM runs on macOS.** For those, build
with `make build-linux`, which targets x86_64 unless `LINUX_ARCH=arm64`, and
`scp` to a box. A Mac runs the vz provider, which `make build-darwin` builds.

Any package a developer might import must still compile on macOS. Keep types and
interfaces pure Go, and put anything that shells out behind a Linux build tag,
with a stub that returns a clear unsupported-platform error.

### The devbox

The devbox is your own throwaway Debian 13 box with `runsc` and Go on it. Set `DEVBOX`
to its SSH name, in the environment or per run: `make itest DEVBOX=my-box`.

```
make devbox-sync     build for linux and install the two binaries on the box
make itest           the same, then run ONE package's integration tests there as root
make devbox-test     the same, for every package
```

`itest` is the loop to use while a ticket is in flight. It installs the two binaries,
copies the source to `~/shard` on the box, and runs
`go test -tags integration -count=1 -v $(ITEST_PKG)` as root. `ITEST_PKG` defaults to
the network, gvisor, sysbox and runc packages; override it to run another one:

```
make itest ITEST_PKG=./services/image/...
```

`devbox-test` is the same target with `ITEST_PKG=./...`.

Most cloud VMs have no `/dev/kvm`, so the devbox covers gVisor and Sysbox, not Firecracker.
Firecracker needs a dedicated server, which is a decision for SHARD-20.

## Tests

Unit tests run anywhere and need no box. `make test` must stay green on macOS.
Anything touching `runsc`, netns or KVM goes behind `//go:build integration` and
runs through `make itest`. CI runs the checks of `make check` one by one, except
`make e2e-test`, plus `govulncheck` and the SDK checks. It runs no integration
test.

**The build tag is the whole mechanism.** A file whose first line is `//go:build
integration` does not exist to the compiler without `-tags integration`, so plain
`go test ./...` never sees it and can never skip it. The `_integration_test.go`
suffix is for humans; keep both. Every such test also guards itself at runtime
(`euid == 0`, the binary is on PATH) and skips rather than fails.

**A test that drives a verb brings its own daemon.** Every verb speaks to a socket,
so the integration tests in `cli/` start one `shard daemon` in `TestMain`, over a
temp root of their own, and drive the verbs against it through `services/client`.
The teardown ends that daemon by its pid and proves its socket is gone. `make e2e`
does the same in the shell. No run ever speaks to the daemon of the systemd unit,
and none of them uses the default root. A host serves one daemon at a time
(SHARD-777), so stop the unit before a run, and a test that needs a daemon of its
own halts the package's one until it ends.

**An integration run gives the host back.** A run owns its temp roots and nothing
else: a record under one of them is what names the process, the cgroup, the
namespace and the veth of a sandbox, so a sweep touches none of the systemd
unit's. `TestMain` refuses a root an earlier run left, and names what it found.
Its teardown removes every sandbox first, because only the daemon that holds the
record can free what the record names, then stops the daemon and sweeps the
mounts, the sandboxes those roots still record, and the roots. The root also
holds the runtime's own state, so a root removed before its sandboxes leaves
their processes, cgroups and namespaces on the host with nothing left to name
them (SHARD-162). Last it drops the bridge and the two nft tables every root
shares, but only once no sandbox has a port on the bridge and no daemon serves
the proxy (SHARD-272). It runs on a pass, on a failure and on an interrupt, and
`pkg/hostclean` is the one place that does it.

**Unit tests keep the daemon out of it.** A `services/` test calls `services/`, and
an `api` handler test serves `httptest`, over a unix socket in a temp dir where the
listener itself is what is under test. Nothing under `make check` starts a daemon
or a sandbox.

## Rules that outrank convenience

- **Refuse, never downgrade.** An unsupported verb fails fast with an error that
  names the provider and the verb. Never fall back to a weaker mechanism.
  Capabilities are per provider, one boolean per optional verb.
- **Break the CLI freely before 1.0.** A verb, a flag or an output may change
  shape in any release, with one changelog line each. Never keep a compatibility
  alias for the old form.
- **A sandbox outlives its processes.** `shard-init` is PID 1 in every sandbox
  and supervises the named processes that `shard run` starts as its children.
  When any or all of them exit, the sandbox stays `running`, and you can still
  exec, pause or fork it. `stop` is the only thing that ends one. No restart
  policy, idle timer or on-exit setting changes that.
- **The daemon never serves its API on TCP.** The only TCP it binds is the
  egress proxy and resolver on the sandbox gateway, and the host ports an
  operator forwarded with `shard port`, each of which carries bytes to one
  sandbox port and never reaches the API. A network address is `shard serve`, a separate
  and unprivileged process that speaks plain HTTP behind a proxy that terminates
  TLS, checks a bearer token and then passes the bytes to the daemon's socket. It is a byte proxy, never a second API. It maps the
  request line to one coarse capability over the daemon's own route patterns and
  checks the token's scopes cover it, and it parses nothing else. A sandbox token
  is the daemon's record, so the front asks the daemon to admit it, and the
  daemon enforces its sandboxes in `checkReach`, before any handler. A route is
  refused to these tokens until its entry in `routes` says otherwise.
- **The daemon is the single writer of the state.** Every verb that changes a
  sandbox, an image, a secret or a policy goes over the socket, so nothing else
  writes those stores and they need no lock between processes. `daemon.lock`
  keeps a second daemon off a root the first one owns, and
  `/var/run/shard/host.lock` keeps a daemon on another root off the bridge and
  the nft table that every root shares. The token ledger is not
  daemon state: the local `tokens` verbs write it under `serve.tokens.lock`.
- **Never log a secret value, and never write one into a state file.** A sandbox
  references a secret by name and never holds a value. A secret is granted to a
  destination, never to a sandbox alone.
- **Host netfilter is the policy of record.** gVisor netstack iptables do not
  survive checkpoint and restore, so re-apply them after every restore.
- **Drive bare `runsc`. No Docker, no containerd.** gVisor checkpoint and restore
  are unreachable through the containerd shim (containerd#12280).

## Code style

- Avoid `else`. An early return reads better than an indented branch.
- **One line per comment, no exceptions.** A comment explains the non-obvious why
  and never what the code already says. If the reason needs a paragraph, it
  belongs in `docs/`, in the ticket, or in the commit message, not above the
  declaration.
- **Run a deslop round before every commit.** Re-read the diff and cut what a
  human would not have written: restated code, multi-line comment blocks,
  defensive checks nothing calls, and anything that does not match the file
  around it.
- **Handle every error explicitly.** Return it, wrapped with context
  (`fmt.Errorf("...: %w", err)`). Never swallow one, never log and continue, and
  never assign one to `_`. If an error is genuinely not worth propagating, that
  is a decision to be asked for, not assumed: the only exception is an explicit
  instruction to "silently log and continue", granted per case, and recorded in
  a comment at the call site that says who decided it and why.
- One word for one thing. The noun is `sandbox`, in the CLI, the docs, the state
  records and the API. Never `instance`, never `box`, never `container`.

## Git

- Branch per ticket: `shard-<n>-<slug>`. Merge through a pull request.
- **Push over SSH, not HTTPS.** An HTTPS push authenticates as the GitHub CLI
  OAuth app, whose token has no `workflow` scope, so any push touching
  `.github/workflows/` is rejected.
