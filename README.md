<div align="center">
  <a href="https://useshards.com"><img alt="shard: sandboxes for agents, on your own hardware" src=".github/assets/hero-nologo.svg" width="100%"></a>

  <br><br>

  <a href="https://github.com/presmihaylov/shard/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/presmihaylov/shard?filter=v*&style=for-the-badge&labelColor=0a1722&color=2d81be&label=release&cacheSeconds=300"></a>
  <a href="https://www.npmjs.com/package/useshards"><img alt="npm" src="https://img.shields.io/npm/v/useshards?style=for-the-badge&labelColor=0a1722&color=2d81be&label=npm"></a>
  <a href="https://pypi.org/project/useshards/"><img alt="PyPI" src="https://img.shields.io/pypi/v/useshards?style=for-the-badge&labelColor=0a1722&color=2d81be&label=pypi"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/presmihaylov/shard?style=for-the-badge&labelColor=0a1722&color=2d81be"></a>

  <p>
    <a href="https://useshards.com"><b>Website</b></a> &nbsp;·&nbsp;
    <a href="https://useshards.com/docs"><b>Docs</b></a> &nbsp;·&nbsp;
    <a href="https://useshards.com/docs/reference/sdks/"><b>TypeScript SDK</b></a> &nbsp;·&nbsp;
    <a href="https://useshards.com/docs/reference/sdks/"><b>Python SDK</b></a>
  </p>
</div>

<br>

<p><b>shard runs sandboxes for AI agents on your own hardware.</b></p>

<p>You choose the isolation you want based on your needs:</p>

<ul>
<li><b>Containers</b> for speed and resource constraints</li>
<li><b>MicroVMs</b> when you need a hard boundary</li>
</ul>

<p>Either way, it's the same commands and API, on a Linux server or a Mac Mini.</p>

----

<p>
<img src=".github/assets/icon-sandbox.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>Pick your isolation</b>: gVisor, Firecracker microVMs, Linux VMs on a Mac, Sysbox or runc, behind the same commands.<br>
<img src=".github/assets/icon-hardware.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>Your own hardware</b>: a Linux server or a Mac Mini. No cloud account needed.<br>
<img src=".github/assets/icon-fork.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>Pause, resume, fork</b>: freeze a sandbox with its memory, pick it up later, or copy a running one.<br>
<img src=".github/assets/icon-snapshot.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>Snapshots</b>: save a stopped sandbox's files and start new sandboxes from them.<br>
<img src=".github/assets/icon-credentials.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>Credential brokering</b>: the sandbox sees a placeholder, the host puts the real key into HTTPS headers for the destinations you approve.<br>
<img src=".github/assets/icon-egress.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>Egress control</b>: you pick which hosts a sandbox is allowed to talk to.<br>
<img src=".github/assets/icon-processes.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>Long-running processes</b>: keep services up, with restart policies and logs built in.<br>
<img src=".github/assets/icon-ports.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>Expose ports</b>: running a web server, API or preview app in a sandbox? Map it to a port on the host, and add <code>--public</code> to reach it from other machines.<br>
<img src=".github/assets/icon-api.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>One API</b>: the CLI and the SDKs speak to the same daemon, on this machine or over <code>shard serve</code>.<br>
<img src=".github/assets/icon-sdks.svg" width="22" height="28" align="top" alt="">&nbsp;&nbsp;<b>SDKs</b>: TypeScript and Python, with the same verbs as the CLI.
</p>

<p align="center">
  <img alt="One machine runs shard and every sandbox; you reach it from the CLI, the SDKs or the API" src=".github/assets/architecture.svg" width="100%">
</p>

## <img height="18" src="https://octicons-col.vercel.app/rocket/2d81be">&nbsp;&nbsp;Getting Started

#### Install the CLI

```sh
curl -fsSL https://useshards.com/install | sh
```

#### Set up the host

```sh
shard setup
```

The guided setup picks the right provider for your hardware and installs everything, asking before it changes anything.

Setting up headlessly, say on a server or in CI? Pass the answers as flags:

```sh
# Linux server, sandboxes in gVisor, starts at boot
shard setup --local --provider gvisor --start-at-boot=true -y

# Linux with /dev/kvm, sandboxes in Firecracker microVMs
shard setup --local --provider firecracker --start-at-boot=true -y

# Apple silicon Mac, sandboxes in Linux VMs
shard setup --local --provider vz --start-at-boot=true -y
```

#### Install an SDK

```sh
npm install useshards   # TypeScript
pip install useshards   # Python
```

**Requirements**

| Host | Providers |
| --- | --- |
| Linux, x86_64 | gVisor, Sysbox, runc, and Firecracker with `/dev/kvm` |
| Linux, arm64 | gVisor, Sysbox and runc; Firecracker is not tested on arm64 yet |
| macOS 14 or later, Apple silicon | vz |

**Limitations**

On Windows, run shard inside WSL 2. An Intel Mac can connect to a remote host, but cannot run sandboxes.

## <img height="18" src="https://octicons-col.vercel.app/terminal/2d81be">&nbsp;&nbsp;CLI

#### Run a command

```sh
shard create --name demo --memory 512MiB alpine:3.20
shard exec demo echo hello
shard shell demo
shard remove --force demo
```

#### Supervised processes

A sandbox starts with no processes. `shard run` starts a named one, which shard-init supervises and restarts when it exits.

```sh
shard create --name web python:3.12
shard run web --name api -- python3 -m http.server 8000
shard ps web
shard logs web api
```

#### Forward a port

```sh
# Start a sandbox and serve a page from it on port 8000
shard create --name site python:3.12
shard exec site sh -c 'mkdir -p /srv && echo "hello from shard" > /srv/index.html'
shard run site --name http -- python3 -m http.server 8000 --directory /srv

# Expose it on port 9000 of the host
shard port add site 9000:8000

curl http://127.0.0.1:9000
# hello from shard
```

#### Pause, resume and fork

```sh
# Start a sandbox and leave some state in it
shard create --name demo alpine:3.20
shard exec demo sh -c 'echo "still here" > /tmp/note'

# Freeze it, then pick it up where it left off
shard pause demo
shard resume demo
shard exec demo cat /tmp/note
# still here

# Copy the running sandbox; the original keeps running
shard fork --name demo2 demo
shard exec demo2 cat /tmp/note
# still here
```

A fork copies the source's memory and files into a new sandbox, and the source keeps running. gVisor, Firecracker and vz support these three verbs. Sysbox and runc refuse them. `shard capabilities` says what your host supports.

#### Snapshots

```sh
# Set up a sandbox once, then stop it
shard create --name base alpine:3.20
shard exec base sh -c 'echo "baked in" > /etc/motd'
shard stop base

# Save its files as a snapshot
shard snapshot create --name base-snap base

# Start a fresh sandbox from the snapshot
shard create --name copy --snapshot base-snap
shard exec copy cat /etc/motd
# baked in
```

A snapshot holds files, not memory. It outlives the sandbox it came from.

#### Secrets and network policy

```sh
# Keep the token on the host, usable only for api.github.com
printf '%s' "$GITHUB_TOKEN" | shard secret set --destination api.github.com GITHUB_TOKEN
shard policy create --allow api.github.com github-only
shard create --name agent --secret GITHUB_TOKEN --policy github-only alpine:3.20
```

The sandbox sees `mock-GITHUB_TOKEN`. In HTTPS request headers to `api.github.com`, the host swaps in the real value. Every other destination is denied, and `shard policy logs agent` shows each decision.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/box-tip-dark.svg">
  <img alt="Tip: every command takes --help, with its options and an example." src=".github/assets/box-tip-light.svg" width="100%">
</picture>

**[CLI docs →](https://useshards.com/docs/reference/cli/)**

## <img height="18" src="https://octicons-col.vercel.app/package/2d81be">&nbsp;&nbsp;SDK

#### Connect from another machine

Mint an API key on the host, and any machine with that key can drive your sandboxes: from the CLI, an SDK or plain HTTP.

Turn on the HTTP API during `shard setup`, then mint a key on the host:

```sh
sudo shard tokens mint --signing-key-file /etc/shard/serve.secret --name my-agent --duration 24h
```

On a Mac, leave out `sudo` and `--signing-key-file`. The `token` field is the API key. On the machine that runs your code:

```sh
export SHARD_REMOTE=https://shard.example.com
export SHARD_API_KEY=<the token>
```

The CLI on that machine now talks to your host:

```sh
shard create --name remote-demo alpine:3.20
shard exec remote-demo echo hello
# hello
```

#### Use an SDK

The SDKs read the same two variables, so the code below runs on your laptop and its sandboxes run on the host.

##### TypeScript

```ts
import { Shard } from "useshards";

const shard = new Shard();
const sandbox = await shard.create({ image: "alpine:3.20", name: "demo" });

const result = await sandbox.exec(["echo", "hello"]);
console.log(result.stdout); // hello

await sandbox.files.write("/tmp/hello.txt", "hi from a file\n");
console.log((await sandbox.exec("cat /tmp/hello.txt")).stdout); // hi from a file

await sandbox.remove({ force: true });
shard.close();
```

**[TypeScript SDK docs →](https://useshards.com/docs/reference/sdks/)**

##### Python

```python
from useshards import Shard

with Shard() as shard:
    sandbox = shard.create("alpine:3.20", name="demo")

    result = sandbox.exec(["echo", "hello"])
    print(result.stdout)  # hello

    sandbox.files.write("/tmp/hello.txt", "hi from a file\n")
    print(sandbox.exec("cat /tmp/hello.txt").stdout)  # hi from a file

    sandbox.remove(force=True)
```

`AsyncShard` has the same verbs for asyncio.

**[Python SDK docs →](https://useshards.com/docs/reference/sdks/)**

## <img height="18" src="https://octicons-col.vercel.app/checklist/2d81be">&nbsp;&nbsp;Essentials

1. [Create a sandbox, run commands and move files](https://useshards.com/docs/essentials/run-commands/)
2. [Stop and start a sandbox](https://useshards.com/docs/essentials/stop-and-start/)
3. [Snapshot a sandbox and create from it](https://useshards.com/docs/essentials/snapshots/)
4. [Pause, resume and fork a sandbox](https://useshards.com/docs/essentials/pause-resume-fork/)
5. [Run a long-running server](https://useshards.com/docs/essentials/long-running-server/)
6. [Expose a port of a sandbox](https://useshards.com/docs/essentials/expose-a-port/)
7. [Give a sandbox an API key with credential brokering](https://useshards.com/docs/essentials/credential-brokering/)
8. [Lock down network access with a policy](https://useshards.com/docs/essentials/network-policy/)
9. [Mint a token and connect remotely](https://useshards.com/docs/essentials/remote-access/)

## <img height="18" src="https://octicons-col.vercel.app/book/2d81be">&nbsp;&nbsp;Guides

- [Run an agent's code in a sandbox](https://useshards.com/docs/guides/run-agent-code/)
- [Run Claude Code in a sandbox](https://useshards.com/docs/guides/claude-code/)
- [Run a browser-use agent in a sandbox](https://useshards.com/docs/guides/browser-agent/)
- [Run Docker inside a sandbox](https://useshards.com/docs/guides/docker/)
- [Run shard on a Mac](https://useshards.com/docs/guides/mac/)
- [Run shard on a Linux server with KVM](https://useshards.com/docs/guides/kvm/)
- [Run shard on a Linux server without KVM](https://useshards.com/docs/quickstart/server/)

**[All docs →](https://useshards.com/docs)**

## <img height="18" src="https://octicons-col.vercel.app/git-pull-request/2d81be">&nbsp;&nbsp;Contributing

Contributions are welcome. For anything bigger than a small fix, open an issue first so we can talk it through. Before sending a pull request, run the checks:

```sh
make check
```

## <img height="18" src="https://octicons-col.vercel.app/law/2d81be">&nbsp;&nbsp;License

[Apache-2.0](LICENSE). See [NOTICE](NOTICE) for attribution.
