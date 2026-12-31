import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { inspect } from "node:util";
import { after, afterEach, before, beforeEach, test } from "node:test";
import { APIError, ProtocolError } from "../src/errors.js";
import { Shard } from "../src/shard.js";
import { FakeDaemon, type Answer, type Request } from "./helpers/daemon.js";
import { portRecord, sandboxRecord } from "./helpers/records.js";
import { certificate } from "./helpers/tls.js";

let dir: string;
let caFile: string;
let daemon: FakeDaemon;
let shard: Shard;
let routes: Map<string, (request: Request) => Answer>;

// The fake daemon serves TLS under a CA the test trusts, so the calls ride https as a real remote does.
before(() => {
  dir = mkdtempSync(join(tmpdir(), "useshards-shard-"));
  caFile = join(dir, "ca.pem");
  writeFileSync(caFile, certificate().cert);
});

after(() => rmSync(dir, { recursive: true, force: true }));

beforeEach(async () => {
  daemon = await FakeDaemon.start(certificate());
  shard = new Shard({ remote: `https://localhost:${daemon.port}`, apiKey: "test-key", caFile });
  routes = new Map([["POST /v0/sandboxes", () => ({ status: 201, json: sandboxRecord() })]]);
  daemon.route = (request) => routes.get(`${request.method} ${request.url.pathname}`)?.(request);
});

afterEach(async () => {
  shard.close();
  await daemon.close();
});

function sent(method: string, path: string, index = 0): Request {
  const request = daemon.requests.filter((r) => r.method === method && r.url.pathname === path)[index];
  assert.ok(request, `the daemon got ${method} ${path}`);

  return request;
}

test("create waits for the sandbox to settle and runs no command", async () => {
  const sandbox = await shard.create({ image: "alpine", name: "web", env: { A: "1" }, memoryMiB: 256 });
  assert.equal(sandbox.id, "sb_1");
  assert.equal(sandbox.info.state, "running");
  const request = sent("POST", "/v0/sandboxes");
  assert.equal(request.url.searchParams.get("wait"), "true");
  assert.deepEqual(JSON.parse(request.body), {
    image: "alpine",
    name: "web",
    env: ["A=1"],
    resources: { memory_mib: 256, vcpus: 0, disk_mib: 0 },
  });
});

test("a create names the variable each secret goes in, and leaves out an empty map", async () => {
  await shard.create({ image: "alpine", secrets: ["TENANT_A_TOKEN"], secretEnv: { TENANT_A_TOKEN: "GITHUB_TOKEN" } });
  const body = JSON.parse(sent("POST", "/v0/sandboxes").body);
  assert.deepEqual([body.secrets, body.secret_env], [["TENANT_A_TOKEN"], { TENANT_A_TOKEN: "GITHUB_TOKEN" }]);
  await shard.create({ image: "alpine", secretEnv: {} });
  assert.equal(JSON.parse(sent("POST", "/v0/sandboxes", 1).body).secret_env, undefined);
});

test("a create sends the secrets the sandbox owns, values and all, and leaves out an empty list", async () => {
  await shard.create({
    image: "alpine",
    sandboxSecrets: [
      { name: "AGENT_KEY", value: "sk_synthetic_0001", destinations: ["api.example.com"], placeholder: "sys_shardph_agent_key", env: "EKSEC_API_KEY" },
      { name: "VAULT_KEY", value: "sk_synthetic_0002", destinations: ["*.example.com"], noEnv: true },
    ],
  });
  assert.deepEqual(JSON.parse(sent("POST", "/v0/sandboxes").body).sandbox_secrets, [
    { name: "AGENT_KEY", value: "sk_synthetic_0001", destinations: ["api.example.com"], placeholder: "sys_shardph_agent_key", env: "EKSEC_API_KEY" },
    { name: "VAULT_KEY", value: "sk_synthetic_0002", destinations: ["*.example.com"], no_env: true },
  ]);
  await shard.create({ image: "alpine", sandboxSecrets: [] });
  assert.equal(JSON.parse(sent("POST", "/v0/sandboxes", 1).body).sandbox_secrets, undefined);
});

test("a create forwards its ports, private unless it says public", async () => {
  await shard.create({ image: "alpine", ports: [{ hostPort: 9000, guestPort: 8000 }, { hostPort: 9443, guestPort: 443, public: true }] });
  assert.deepEqual(JSON.parse(sent("POST", "/v0/sandboxes").body).ports, [
    { host_port: 9000, guest_port: 8000 },
    { host_port: 9443, guest_port: 443, public: true },
  ]);
  await shard.create({ image: "alpine", ports: [] });
  assert.equal(JSON.parse(sent("POST", "/v0/sandboxes", 1).body).ports, undefined);
});

test("ports reads every page of every sandbox's forwards", async () => {
  routes.set("GET /v0/ports", (request) => {
    if (request.url.searchParams.get("cursor") === "9000") {
      return { status: 200, json: { ports: [portRecord({ sandbox: "sb_2", sandbox_name: undefined, host_port: 9100 })], next: null } };
    }

    return { status: 200, json: { ports: [portRecord()], next: "9000" } };
  });
  const listed = await shard.ports();
  assert.deepEqual(
    listed.map((each) => [each.sandbox, each.sandboxName, each.hostPort]),
    [
      ["sb_1", "web", 9000],
      ["sb_2", null, 9100],
    ],
  );
  assert.equal(sent("GET", "/v0/ports", 1).url.searchParams.get("cursor"), "9000");
});

test("a create from a snapshot leaves the memory to the snapshot", async () => {
  await shard.create({ snapshot: "snap" });
  assert.deepEqual(JSON.parse(sent("POST", "/v0/sandboxes").body), { snapshot: "snap", resources: { vcpus: 0, disk_mib: 0 } });
});

test("a create sends a swap of 0, which is no swap, and leaves an absent one to the daemon", async () => {
  await shard.create({ image: "alpine", swapMiB: 0 });
  assert.deepEqual(JSON.parse(sent("POST", "/v0/sandboxes").body).resources, { vcpus: 0, disk_mib: 0, swap_mib: 0 });
});

test("a create sends a stop grace of 0, which kills at once, and leaves an absent one to the daemon", async () => {
  await shard.create({ image: "alpine", stopGraceSeconds: 0 });
  assert.equal(JSON.parse(sent("POST", "/v0/sandboxes").body).stop_grace_seconds, 0);
  await shard.create({ image: "alpine" });
  assert.equal("stop_grace_seconds" in JSON.parse(sent("POST", "/v0/sandboxes", 1).body), false);
});

test("a create names an image or a snapshot, exactly one", async () => {
  await assert.rejects(shard.create({}), TypeError);
  await assert.rejects(shard.create({ image: "alpine", snapshot: "snap" }), TypeError);
  assert.equal(daemon.requests.length, 0);
});

test("a create whose sandbox failed answers it, failed", async () => {
  routes.set("POST /v0/sandboxes", () => ({ status: 201, json: sandboxRecord({ state: "failed", failed_reason: "pull failed" }) }));
  const sandbox = await shard.create({ image: "alpine" });
  assert.equal(sandbox.info.state, "failed");
  assert.equal(sandbox.info.failedReason, "pull failed");
});

test("list reads every page", async () => {
  routes.set("GET /v0/sandboxes", (request) => {
    if (request.url.searchParams.get("cursor") === "c2") {
      return { status: 200, json: { sandboxes: [sandboxRecord({ id: "sb_2" })], next: null, warnings: ["second unreadable entry"] } };
    }

    return { status: 200, json: { sandboxes: [sandboxRecord()], next: "c2", warnings: ["first unreadable entry"] } };
  });
  const listed = await shard.list({ all: true });
  assert.deepEqual(
    listed.sandboxes.map((each) => each.id),
    ["sb_1", "sb_2"],
  );
  assert.deepEqual(listed.warnings, ["first unreadable entry", "second unreadable entry"]);
  assert.equal(sent("GET", "/v0/sandboxes", 1).url.searchParams.get("all"), "true");
});

test("secret list keeps warnings from empty and readable pages", async () => {
  routes.set("GET /v0/secrets", (request) => {
    const cursor = request.url.searchParams.get("cursor");
    if (cursor === "c3") {
      return { status: 200, json: { secrets: [], next: null } };
    }
    if (cursor === "c2") {
      return { status: 200, json: {
        secrets: [{ name: "token", destinations: [], placeholder: "ph_1", updated_at: "2026-10-04T10:00:00Z" }],
        next: "c3", warnings: ["second unreadable secret"],
      } };
    }
    return { status: 200, json: { secrets: [], next: "c2", warnings: ["first unreadable secret"] } };
  });
  const listed = await shard.secrets.list();
  assert.deepEqual(listed.secrets.map((each) => each.name), ["token"]);
  assert.deepEqual(listed.warnings, ["first unreadable secret", "second unreadable secret"]);
});

test("partial lists keep each warning once in first-seen order", async () => {
  for (const key of ["sandboxes", "secrets"] as const) {
    routes.set(`GET /v0/${key}`, (request) => {
      if (request.url.searchParams.has("cursor")) {
        return { status: 200, json: { [key]: [], next: null, warnings: ["first", "third", "First"] } };
      }
      return { status: 200, json: { [key]: [], next: "c2", warnings: ["second", "first", "second"] } };
    });
    const list = key === "sandboxes" ? () => shard.list() : () => shard.secrets.list();
    assert.deepEqual((await list()).warnings, ["second", "first", "third", "First"]);
    assert.deepEqual((await list()).warnings, ["second", "first", "third", "First"]);
  }
});

test("a secret removal keeps the holders on its conflict", async () => {
  routes.set("DELETE /v0/secrets/token", () => ({ status: 409, json: {
    error: { code: "in_use", message: "the secret has a grant", holders: ["sb_1", "sb_2"] },
  } }));
  await assert.rejects(shard.secrets.remove("token"), (err) => {
    assert.ok(err instanceof APIError);
    assert.equal(err.status, 409);
    assert.equal(err.code, "in_use");
    assert.deepEqual(err.holders, ["sb_1", "sb_2"]);
    return true;
  });
});

test("an http remote warns once per client, in the CLI's words, and answers as https does", async () => {
  const plain = await FakeDaemon.start();
  plain.route = () => ({ status: 200, json: { version: "0.9.0", api_version: "v0" } });
  const warnings: Error[] = [];
  const listen = (warning: Error): void => {
    warnings.push(warning);
  };
  process.on("warning", listen);
  const clients = [new Shard({ remote: plain.url, apiKey: "test-key" }), new Shard({ remote: plain.url, apiKey: "test-key" })];
  try {
    for (const client of clients) {
      assert.deepEqual(await client.version(), { version: "0.9.0", apiVersion: "v0" });
      await client.version();
    }
    await new Promise((resolve) => setImmediate(resolve));
    const cli = "Warning: HTTP does not encrypt this connection. Use it only on localhost or through a trusted encrypted network.";
    assert.deepEqual(
      warnings.map((warning) => `${warning.name}: ${warning.message}`),
      [cli, cli],
    );
  } finally {
    process.off("warning", listen);
    clients.forEach((client) => client.close());
    await plain.close();
  }
});

test("printing a client, a sandbox or an attached command never shows the API key", async () => {
  const exec = {
    exec: "ex_1",
    sandbox: "sb_1",
    command: ["sleep", "9"],
    state: "running",
    exit_status: null,
    started_at: "2026-10-04T10:00:00Z",
    exited_at: null,
    truncated: false,
    lost_bytes: 0,
  };
  routes.set("POST /v0/sandboxes/sb_1/exec", () => ({ status: 201, json: exec }));
  daemon.upgrade = () => undefined;
  const sandbox = await shard.create({ image: "alpine" });
  const command = await sandbox.exec("sleep 9", { background: true });
  const peer = await daemon.peer(0);
  for (const handle of [shard, sandbox, command]) {
    assert.doesNotMatch(inspect(handle, { depth: Infinity, showHidden: true }), /test-key/);
    assert.doesNotMatch(JSON.stringify(handle), /test-key/);
  }
  peer.exit({ code: 0, signal: 0, lost_bytes: 0 });
  peer.close();
  await command.wait();
});

test("version and capabilities read the daemon's records", async () => {
  routes.set("GET /v0/version", () => ({ status: 200, json: { version: "0.9.0", api_version: "v0" } }));
  const verbs = { create: true, start: true, stop: true, remove: true, pause: false, resume: false, fork: false, snapshot: true, resize: true, port: true, swap: false, disk_grow: true, rebuild: true };
  routes.set("GET /v0/capabilities", () => ({ status: 200, json: verbs }));
  assert.deepEqual(await shard.version(), { version: "0.9.0", apiVersion: "v0" });
  const { disk_grow: diskGrow, ...rest } = verbs;
  assert.deepEqual(await shard.capabilities(), { ...rest, diskGrow });
});

test("a capability that is not a boolean is a protocol error", async () => {
  const verbs = { create: true, start: true, stop: true, remove: true, pause: true, resume: true, fork: true, snapshot: "yes", resize: true, swap: true, disk_grow: true };
  routes.set("GET /v0/capabilities", () => ({ status: 200, json: verbs }));
  await assert.rejects(shard.capabilities(), ProtocolError);
});

test("a policy attach keeps the handle's info current", async () => {
  const sandbox = await shard.create({ image: "alpine" });
  routes.set("PUT /v0/sandboxes/sb_1/policy", () => ({ status: 200, json: sandboxRecord({ policy: "web" }) }));
  routes.set("DELETE /v0/sandboxes/sb_1/policy", () => ({ status: 200, json: sandboxRecord() }));
  await shard.policies.attach(sandbox, "web");
  assert.equal(sandbox.info.policy, "web");
  assert.deepEqual(JSON.parse(sent("PUT", "/v0/sandboxes/sb_1/policy").body), { policy: "web" });
  assert.equal((await shard.policies.detach("sb_1")).policy, null);
  assert.equal(sandbox.info.policy, "web", "a detach by id leaves a handle as it was");
});

test("a policy set sends the rules as written", async () => {
  routes.set("PUT /v0/policies/web", () => ({
    status: 200,
    json: { name: "web", rules: [{ action: "allow", destination: { kind: "domain", value: "example.com" } }], holders: [], dns: "closed" },
  }));
  const set = await shard.policies.set("web", [{ action: "allow", rule: "example.com" }]);
  assert.deepEqual(JSON.parse(sent("PUT", "/v0/policies/web").body), { rules: [{ action: "allow", rule: "example.com" }] });
  assert.deepEqual(set.rules, [{ action: "allow", rule: "example.com" }]);
});

test("secrets set, remove with force, grant and ungrant", async () => {
  routes.set("PUT /v0/secrets/token", () => ({
    status: 200,
    json: { name: "token", destinations: ["api.example.com"], placeholder: "ph_1", updated_at: "2026-10-04T10:00:00Z" },
  }));
  routes.set("DELETE /v0/secrets/token", () => ({ status: 204 }));
  routes.set("POST /v0/sandboxes/sb_1/secrets/token", () => ({ status: 200, json: sandboxRecord({ secrets: ["token"] }) }));
  routes.set("DELETE /v0/sandboxes/sb_1/secrets/token", () => ({ status: 200, json: sandboxRecord() }));
  const info = await shard.secrets.set("token", { value: "s3cr3t", destinations: ["api.example.com"] });
  assert.equal(info.placeholder, "ph_1");
  assert.deepEqual(JSON.parse(sent("PUT", "/v0/secrets/token").body), { value: "s3cr3t", destinations: ["api.example.com"] });
  await shard.secrets.remove("token", { force: true });
  assert.equal(sent("DELETE", "/v0/secrets/token").url.searchParams.get("force"), "true");
  assert.deepEqual((await shard.secrets.grant("sb_1", "token")).secrets, ["token"]);
  assert.deepEqual((await shard.secrets.ungrant("sb_1", "token")).secrets, []);
});

test("an ssh key is made, allowed on a server and granted", async () => {
  const key = {
    name: "web", public_key: "ssh-ed25519 AAAA web", fingerprint: "SHA256:k", sandboxes: ["agent"], updated_at: "2026-12-31T10:00:00Z",
    servers: [{ user: "deploy", host: "web.example.com", port: 22, host_key: "ssh-ed25519 BBBB" }],
  };
  routes.set("POST /v0/ssh-keys", () => ({ status: 201, json: { ...key, servers: [], sandboxes: [] } }));
  routes.set("PUT /v0/ssh-keys/web", () => ({ status: 200, json: key }));
  routes.set("GET /v0/ssh-keys", () => ({ status: 200, json: { ssh_keys: [key], next: null } }));
  routes.set("POST /v0/ssh-host-keys/scan", () => ({ status: 200, json: { host_key: "ssh-ed25519 BBBB", fingerprint: "SHA256:h" } }));
  routes.set("PUT /v0/ssh-keys/web/servers", () => ({ status: 200, json: key }));
  routes.set("DELETE /v0/ssh-keys/web/servers", () => ({ status: 200, json: { ...key, servers: [] } }));
  routes.set("PUT /v0/sandboxes/sb_1/ssh-keys/web", () => ({ status: 200, json: sandboxRecord({ ssh_keys: ["web"] }) }));
  routes.set("DELETE /v0/sandboxes/sb_1/ssh-keys/web", () => ({ status: 200, json: sandboxRecord() }));

  assert.deepEqual((await shard.sshKeys.create("web")).servers, []);
  await shard.sshKeys.set("web", "PEM", { force: true });
  assert.deepEqual(JSON.parse(sent("PUT", "/v0/ssh-keys/web").body), { private_key: "PEM", force: true });
  const { hostKey } = await shard.sshKeys.scan("web.example.com");
  const allowed = await shard.sshKeys.allow("web", { user: "deploy", host: "web.example.com" }, hostKey);
  assert.deepEqual(allowed.servers, [{ user: "deploy", host: "web.example.com", port: 22, hostKey: "ssh-ed25519 BBBB" }]);
  assert.deepEqual(JSON.parse(sent("PUT", "/v0/ssh-keys/web/servers").body), { user: "deploy", host: "web.example.com", host_key: "ssh-ed25519 BBBB" });
  assert.deepEqual((await shard.sshKeys.list()).sshKeys.map((each) => each.sandboxes), [["agent"]]);
  assert.deepEqual((await shard.sshKeys.grant("sb_1", "web")).sshKeys, ["web"]);
  assert.deepEqual((await shard.sshKeys.ungrant("sb_1", "web")).sshKeys, []);
  assert.deepEqual((await shard.sshKeys.disallow("web", { user: "deploy", host: "web.example.com" })).servers, []);
  await shard.create({ image: "alpine", sshKeys: ["web"] });
  assert.deepEqual(JSON.parse(sent("POST", "/v0/sandboxes").body).ssh_keys, ["web"]);
});

test("a sandbox's own secret is set, listed with its owner and never a value, and removed", async () => {
  routes.set("PUT /v0/sandboxes/web/secrets/AGENT_KEY", () => ({
    status: 200,
    json: { name: "AGENT_KEY", owner: "sandbox", placeholder: "sys_shardph_agent_key", destinations: ["api.example.com"], env: "EKSEC_API_KEY", updated_at: "2026-12-19T10:00:00Z" },
  }));
  routes.set("GET /v0/sandboxes/web/secrets", () => ({
    status: 200,
    json: { secrets: [
      { name: "AGENT_KEY", owner: "sandbox", placeholder: "sys_shardph_agent_key", destinations: ["api.example.com"], env: "EKSEC_API_KEY", updated_at: "2026-12-19T10:00:00Z" },
      { name: "TOKEN", owner: "host", placeholder: "mock-TOKEN", destinations: [], no_env: true, updated_at: "0001-01-01T00:00:00Z" },
    ] },
  }));
  routes.set("DELETE /v0/sandboxes/web/secrets/AGENT_KEY", () => ({ status: 200, json: sandboxRecord() }));

  const set = await shard.sandboxSecrets.set("web", "AGENT_KEY", { value: "sk_synthetic_0001", destinations: ["api.example.com"], env: "EKSEC_API_KEY" });
  assert.deepEqual(JSON.parse(sent("PUT", "/v0/sandboxes/web/secrets/AGENT_KEY").body), { value: "sk_synthetic_0001", destinations: ["api.example.com"], env: "EKSEC_API_KEY" });
  assert.deepEqual([set.owner, set.env, set.noEnv], ["sandbox", "EKSEC_API_KEY", false]);

  await shard.sandboxSecrets.set("web", "AGENT_KEY", { value: "sk_synthetic_0002" });
  assert.deepEqual(JSON.parse(sent("PUT", "/v0/sandboxes/web/secrets/AGENT_KEY", 1).body), { value: "sk_synthetic_0002" }, "a rotation sends the value alone");

  const listed = await shard.sandboxSecrets.list("web");
  assert.deepEqual(listed.map((each) => [each.name, each.owner, each.env, each.noEnv]), [["AGENT_KEY", "sandbox", "EKSEC_API_KEY", false], ["TOKEN", "host", null, true]]);

  assert.deepEqual((await shard.sandboxSecrets.remove("web", "AGENT_KEY")).sandboxSecrets, []);
});

test("a grant names its variable, and the record says where the placeholder went", async () => {
  routes.set("POST /v0/sandboxes/sb_1/secrets/TENANT_A_TOKEN", () => ({
    status: 200,
    json: sandboxRecord({ secrets: ["TENANT_A_TOKEN"], secret_env: { TENANT_A_TOKEN: "GITHUB_TOKEN" } }),
  }));
  const info = await shard.secrets.grant("sb_1", "TENANT_A_TOKEN", { env: "GITHUB_TOKEN" });
  assert.deepEqual(JSON.parse(sent("POST", "/v0/sandboxes/sb_1/secrets/TENANT_A_TOKEN").body), { env: "GITHUB_TOKEN" });
  assert.deepEqual(info.secretEnv, { TENANT_A_TOKEN: "GITHUB_TOKEN" });

  routes.set("POST /v0/sandboxes/sb_1/secrets/TOKEN", () => ({ status: 200, json: sandboxRecord({ secrets: ["TOKEN"], secret_env: { TOKEN: "" } }) }));
  assert.deepEqual((await shard.secrets.grant("sb_1", "TOKEN", { noEnv: true })).secretEnv, { TOKEN: "" });
  assert.deepEqual(JSON.parse(sent("POST", "/v0/sandboxes/sb_1/secrets/TOKEN").body), { no_env: true });
});

test("a snapshot create names its sandbox by id", async () => {
  const sandbox = await shard.create({ image: "alpine" });
  routes.set("POST /v0/snapshots", () => ({
    status: 201,
    json: {
      id: "sn_1",
      name: "snap",
      source: "sb_1",
      image: "alpine",
      digest: "sha256:abc",
      provider: "gvisor",
      disk_mib: 1024,
      memory_mib: 512,
      size: 4096,
      created_at: "2026-10-04T10:00:00Z",
    },
  }));
  const snapshot = await shard.snapshots.create(sandbox, { name: "snap" });
  assert.equal(snapshot.id, "sn_1");
  assert.equal(snapshot.sourceName, null);
  assert.deepEqual(JSON.parse(sent("POST", "/v0/snapshots").body), { sandbox: "sb_1", name: "snap" });
});
