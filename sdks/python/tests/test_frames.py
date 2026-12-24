from __future__ import annotations

import struct

import pytest

from useshards._frames import FRAGMENT_LIMIT, OP_BINARY, OP_CONTINUATION, MessageReader
from useshards.errors import ProtocolError


def frame(opcode: int, payload: bytes, *, fin: bool = True) -> bytes:
    return struct.pack("!BB", (0x80 if fin else 0) | opcode, len(payload)) + payload


def test_a_message_in_more_fragments_than_the_limit_is_refused_empty_ones_counted() -> None:
    reader = MessageReader()
    reader.feed(frame(OP_BINARY, b"", fin=False))
    for i in range(1, FRAGMENT_LIMIT - 1):
        reader.feed(frame(OP_CONTINUATION, b"x" * (i % 2), fin=False))
    [message] = reader.feed(frame(OP_CONTINUATION, b"end"))
    assert (message.opcode, message.payload) == (OP_BINARY, b"x" * (FRAGMENT_LIMIT // 2 - 1) + b"end")
    reader.feed(frame(OP_BINARY, b"", fin=False))
    for _ in range(1, FRAGMENT_LIMIT):
        reader.feed(frame(OP_CONTINUATION, b"", fin=False))
    with pytest.raises(ProtocolError, match=f"more than {FRAGMENT_LIMIT} fragments"):
        reader.feed(frame(OP_CONTINUATION, b""))
