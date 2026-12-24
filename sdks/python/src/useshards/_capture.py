"""The output a command result keeps: the newest bytes of stdout and stderr together, up to a limit."""

from __future__ import annotations

from array import array

from ._wire import STDOUT

DEFAULT_OUTPUT_LIMIT = 8 * 1024 * 1024


class OutputCapture:
    """Holds the kept bytes in one buffer, so a flood of tiny chunks costs the bytes kept, not an object per chunk."""

    def __init__(self, limit: int) -> None:
        if limit < 0:
            raise ValueError("output_limit_bytes must be 0 or more")
        self._limit = limit
        self._kept = bytearray()
        # Each run is a stretch of one stream: its length, positive for stdout and negative for stderr.
        self._runs = array("q")
        self._first = 0

    def add(self, stream: int, data: bytes) -> None:
        if self._limit == 0 or not data:
            return
        if len(data) >= self._limit:
            self._kept.clear()
            self._runs = array("q")
            self._first = 0
            data = data[len(data) - self._limit :]
        self._kept += data
        run = len(data) if stream == STDOUT else -len(data)
        if len(self._runs) > self._first and (self._runs[-1] > 0) == (run > 0):
            self._runs[-1] += run
        else:
            self._runs.append(run)
        self._drop(len(self._kept) - self._limit)

    def output(self) -> tuple[bytes, bytes]:
        out, err = bytearray(), bytearray()
        at = 0
        with memoryview(self._kept) as kept:
            for i in range(self._first, len(self._runs)):
                run = self._runs[i]
                size = abs(run)
                (out if run > 0 else err).extend(kept[at : at + size])
                at += size
        return bytes(out), bytes(err)

    def _drop(self, over: int) -> None:
        if over <= 0:
            return
        # CPython drops a bytearray's head by moving its start, not by copying what is left.
        del self._kept[:over]
        runs = self._runs
        while over > 0:
            run = runs[self._first]
            if abs(run) > over:
                runs[self._first] = run - over if run > 0 else run + over
                return
            over -= abs(run)
            self._first += 1
        if self._first > 1024 and self._first * 2 > len(runs):
            del runs[: self._first]
            self._first = 0
