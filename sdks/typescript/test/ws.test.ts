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

test("a flood of pings gets a pong at a time, never one write per ping", async () => {
  const ws = await WebSocket.connect(transport, "/v0/sandboxes/sb_1/exec/ex_1/attach", "attach");
  const peer = await daemon.peer(0);
  const pings = Buffer.concat(Array.from({ length: 1000 }, () => serverFrame(opPing, Buffer.from("p"))));
  peer.socket.write(Buffer.concat([pings, serverFrame(opBinary, Buffer.from("after"))]));
  const message = await ws.receive();
  assert.equal(message?.payload.toString(), "after");
  // The first pong's write has long finished by now, so the next ping is answered.
  await new Promise((resolve) => setTimeout(resolve, 50));
  peer.socket.write(serverFrame(opPing, Buffer.from("q")));
  peer.socket.write(serverFrame(opBinary, Buffer.from("later")));
  assert.equal((await ws.receive())?.payload.toString(), "later");
  await ws.close();
  const pongs: string[] = [];
  for (let frame = await peer.next(); frame; frame = await peer.next()) {
    if (frame.opcode === opPong) {
      pongs.push(frame.payload.toString());
    }
  }
  assert.ok(pongs.length >= 2 && pongs.length < 10, `the client wrote ${pongs.length} pongs`);
  assert.equal(pongs.at(-1), "q");
});
