import assert from "node:assert/strict";
import { afterEach, beforeEach, test } from "node:test";
import { opBinary, opPing, opPong } from "../src/frames.js";
import { Transport } from "../src/transport.js";
import { WebSocket } from "../src/ws.js";
import { FakeDaemon, serverFrame } from "./helpers/daemon.js";

let daemon: FakeDaemon;
let transport: Transport;

beforeEach(async () => {
  daemon = await FakeDaemon.start();
  transport = new Transport({ baseUrl: daemon.url, apiKey: "test-key", ca: undefined });
  daemon.upgrade = () => undefined;
});

afterEach(async () => {
  transport.close();
  await daemon.close();
});

test("a flood of pings gets a pong at a time, never one write per ping, and the newest ping its answer", async () => {
  const ws = await WebSocket.connect(transport, "/v0/sandboxes/sb_1/exec/ex_1/attach", "attach");
  const peer = await daemon.peer(0);
  const pings = Buffer.concat(Array.from({ length: 999 }, () => serverFrame(opPing, Buffer.from("p"))));
  peer.socket.write(Buffer.concat([pings, serverFrame(opPing, Buffer.from("z")), serverFrame(opBinary, Buffer.from("after"))]));
  assert.equal((await ws.receive())?.payload.toString(), "after");
  const pongs: string[] = [];
  while (!pongs.includes("z")) {
    const frame = await peer.next();
    assert.ok(frame, `the connection ended before the newest ping's pong, after ${pongs.length} pongs`);
    if (frame.opcode === opPong) {
      pongs.push(frame.payload.toString());
    }
  }
  assert.ok(pongs.length < 10, `the client wrote ${pongs.length} pongs`);
  await ws.close();
});
