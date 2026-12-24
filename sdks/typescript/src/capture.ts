// The output a command result keeps: the newest bytes of stdout and stderr together, up to a limit.
import { stdout, type OutputStream } from "./wire.js";

export const defaultOutputLimit = 8 * 1024 * 1024;
const blockLimit = 64 * 1024;

export class OutputCapture {
  // The kept bytes in arrival order, copied into blocks, so a flood of tiny chunks holds one buffer per block and pins no message.
  private blocks: Buffer[] = [];
  private start = 0;
  private end = 0;
  private size = 0;
  // One run per stream switch, stdout as its length and stderr as the negative, so this grows with the bytes kept and never with the chunk count.
  private runs: number[] = [];
  private head = 0;
  private readonly blockSize: number;

  constructor(private readonly limit: number) {
    if (!Number.isSafeInteger(limit) || limit < 0) {
      throw new RangeError("outputLimitBytes must be a whole number of 0 or more");
    }
    this.blockSize = Math.max(1, Math.min(limit, blockLimit));
  }

  add(stream: OutputStream, bytes: Uint8Array): void {
    if (this.limit === 0 || bytes.length === 0) {
      return;
    }
    const kept = bytes.length > this.limit ? bytes.subarray(bytes.length - this.limit) : bytes;
    this.drop(this.size + kept.length - this.limit);
    this.write(kept);
    const run = stream === stdout ? kept.length : -kept.length;
    const last = this.runs.length > this.head ? (this.runs[this.runs.length - 1] ?? 0) : 0;
    if (Math.sign(last) === Math.sign(run)) {
      this.runs[this.runs.length - 1] = last + run;

      return;
    }
    this.runs.push(run);
  }

  /** reset drops everything, as an attach replays the daemon's buffer from its oldest byte. */
  reset(): void {
    this.blocks = [];
    this.start = 0;
    this.end = 0;
    this.size = 0;
    this.runs = [];
    this.head = 0;
  }

  output(): { stdout: Buffer; stderr: Buffer } {
    let outSize = 0;
    for (let i = this.head; i < this.runs.length; i++) {
      outSize += Math.max(0, this.runs[i] ?? 0);
    }
    const out = Buffer.alloc(outSize);
    const err = Buffer.alloc(this.size - outSize);
    let outAt = 0;
    let errAt = 0;
    let block = 0;
    let offset = this.start;
    for (let i = this.head; i < this.runs.length; i++) {
      const run = this.runs[i] ?? 0;
      for (let left = Math.abs(run); left > 0; ) {
        const bytes = this.blocks[block] ?? Buffer.alloc(0);
        const n = Math.min(left, this.filled(block) - offset);
        const piece = bytes.subarray(offset, offset + n);
        if (run > 0) {
          out.set(piece, outAt);
          outAt += n;
        }
        if (run < 0) {
          err.set(piece, errAt);
          errAt += n;
        }
        left -= n;
        offset += n;
        if (offset === this.filled(block)) {
          block++;
          offset = 0;
        }
      }
    }

    return { stdout: out, stderr: err };
  }

  /** drop lets go of the n oldest bytes, from the oldest run and the oldest block. */
  private drop(n: number): void {
    for (let left = n; left > 0 && this.head < this.runs.length; ) {
      const run = this.runs[this.head] ?? 0;
      const take = Math.min(left, Math.abs(run));
      this.runs[this.head] = run - Math.sign(run) * take;
      if (take === Math.abs(run)) {
        this.head++;
      }
      left -= take;
      this.skip(take);
    }
    // The spent runs of a long command would otherwise grow the array without end.
    if (this.head > 1024 && this.head * 2 > this.runs.length) {
      this.runs = this.runs.slice(this.head);
      this.head = 0;
    }
  }

  private skip(n: number): void {
    this.size -= n;
    this.start += n;
    while (this.blocks.length > 0 && this.start >= this.filled(0)) {
      this.start -= this.filled(0);
      this.blocks.shift();
      if (this.blocks.length === 0) {
        this.end = 0;
      }
    }
  }

  private write(bytes: Uint8Array): void {
    for (let at = 0; at < bytes.length; ) {
      if (this.blocks.length === 0 || this.end === this.blockSize) {
        this.blocks.push(Buffer.alloc(this.blockSize));
        this.end = 0;
      }
      const block = this.blocks[this.blocks.length - 1] ?? Buffer.alloc(0);
      const n = Math.min(bytes.length - at, this.blockSize - this.end);
      block.set(bytes.subarray(at, at + n), this.end);
      this.end += n;
      at += n;
    }
    this.size += bytes.length;
  }

  /** filled is how many bytes block i holds: every block is full but the last. */
  private filled(i: number): number {
    return i === this.blocks.length - 1 ? this.end : this.blockSize;
  }
}
