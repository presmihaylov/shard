import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import { ProtocolError, ResponseTooLargeError, ServerError, ShardConnectionError } from "../src/errors.js";
import { Transport } from "../src/transport.js";
import { FakeDaemon } from "./helpers/daemon.js";
import { certificate } from "./helpers/tls.js";

const opened: Array<{ daemon: FakeDaemon; transport: Transport }> = [];

afterEach(async () => {
  for (const { daemon, transport } of opened.splice(0)) {
    transport.close();
    await daemon.close();
  }
});

async function open(timeoutMs?: number): Promise<{ daemon: FakeDaemon; transport: Transport }> {
  const daemon = await FakeDaemon.start();
  const transport = new Transport({ baseUrl: daemon.url, apiKey: "test-key", ca: undefined }, timeoutMs);
  opened.push({ daemon, transport });

  return { daemon, transport };
}

test("a call sends its JSON and its query, and answers the daemon's JSON", async () => {
  const { daemon, transport } = await open();
  daemon.route = (request) => ({ status: 200, json: { method: request.method, query: request.url.search, body: JSON.parse(request.body) } });
  const { data } = await transport.api.POST("/v0/sandboxes", { params: { query: { wait: true } }, body: { image: "alpine" } });
  assert.deepEqual(data, { method: "POST", query: "?wait=true", body: { image: "alpine" } });
  const request = daemon.requests[0];
  assert.ok(request);
  assert.equal(request.headers["content-type"], "application/json");
  assert.equal(request.headers.authorization, "Bearer test-key");
});

test("an empty body answers undefined", async () => {
  const { daemon, transport } = await open();
  daemon.route = () => ({ status: 204 });
  const { data } = await transport.api.DELETE("/v0/sandboxes/{id}", { params: { path: { id: "sb_1" } } });
  assert.equal(data, undefined);
});

test("a body that is not JSON is a protocol error, and a refusal is the daemon's error", async () => {
  const { daemon, transport } = await open();
  daemon.route = (request) => (request.method === "GET" ? { status: 200, raw: "<html>" } : { status: 502, raw: "bad gateway" });
  const notJSON = (err: unknown) => err instanceof ProtocolError && /not JSON$/.test(err.message);
  await assert.rejects(transport.api.GET("/v0/sandboxes"), notJSON);
  await assert.rejects(transport.api.POST("/v0/sandboxes", { body: {} }), (err: unknown) => err instanceof ServerError && err.detail === "bad gateway");
});

test("a daemon that does not answer in time is a connection error, and the waiting fetch waits", async () => {
  const { daemon, transport } = await open(100);
  daemon.route = async (request) => {
    await new Promise((resolve) => setTimeout(resolve, 300));

    return { status: 200, json: { waited: request.url.pathname } };
  };
  const late = (err: unknown) => err instanceof ShardConnectionError && /did not answer in time$/.test(err.message);
  await assert.rejects(transport.api.GET("/v0/version"), late);
  const { data } = await transport.api.GET("/v0/capabilities", { fetch: transport.waiting });
  assert.deepEqual(data, { waited: "/v0/capabilities" });
});

test("an abort rejects with the caller's reason", async () => {
  const { daemon, transport } = await open();
  daemon.route = () => new Promise(() => undefined);
  const controller = new AbortController();
  const reason = new Error("caller gave up");
  const called = transport.api.GET("/v0/version", { signal: controller.signal });
  controller.abort(reason);
  await assert.rejects(called, (err: unknown) => err === reason);
});

test("a daemon that is not there is a connection error that names the call", async () => {
  const { daemon, transport } = await open();
  await daemon.close();
  opened.length = 0;
  const named = (err: unknown) => err instanceof ShardConnectionError && err.message.startsWith("GET /v0/version: ");
  await assert.rejects(transport.api.GET("/v0/version"), named);
  transport.close();
});

test("https trusts the CA it is given", async () => {
  const tls = certificate();
  const daemon = await FakeDaemon.start(tls);
  daemon.route = () => ({ status: 200, json: { ok: true } });
  const trusted = new Transport({ baseUrl: `https://localhost:${daemon.port}`, apiKey: "test-key", ca: tls.cert });
  const untrusted = new Transport({ baseUrl: `https://localhost:${daemon.port}`, apiKey: "test-key", ca: undefined });
  try {
    assert.deepEqual((await trusted.api.GET("/v0/version")).data, { ok: true });
    await assert.rejects(untrusted.api.GET("/v0/version"), ShardConnectionError);
  } finally {
    trusted.close();
    untrusted.close();
    await daemon.close();
  }
});

test("an answer read whole stops past maxResponseBytes, declared up front or not, and a stream is not cut", async () => {
  const daemon = await FakeDaemon.start();
  const transport = new Transport({ baseUrl: daemon.url, apiKey: "test-key", ca: undefined, maxResponseBytes: 10 });
  opened.push({ daemon, transport });
  daemon.route = (request) => {
    const query = request.url.searchParams;
    const headers: Record<string, string> = query.has("chunked") ? { "transfer-encoding": "chunked" } : {};

    return { status: Number(query.get("status") ?? 200), headers, raw: "x".repeat(Number(query.get("size"))) };
  };
  const big = (err: unknown) => err instanceof ResponseTooLargeError && err.limit === 10 && /^GET \/f: the answer runs past the 10 bytes/.test(err.message);
  assert.equal((await transport.fetch("GET", "/f", { query: { size: "10" } })).body.length, 10);
  assert.equal((await transport.fetch("GET", "/f", { query: { size: "3", chunked: "1" } })).body.length, 3);
  await assert.rejects(transport.fetch("GET", "/f", { query: { size: "11" } }), big);
  await assert.rejects(transport.fetch("GET", "/f", { query: { size: "11", chunked: "1" } }), big);
  await assert.rejects(transport.fetch("GET", "/f", { query: { size: "11", status: "500" } }), big);
  const { body } = await transport.open("GET", "/f", { query: { size: "1000", chunked: "1" } });
  let streamed = 0;
  for await (const chunk of body) {
    streamed += chunk.length;
  }
  assert.equal(streamed, 1000);
});
