from __future__ import annotations

import asyncio
import tracemalloc
import warnings
from pathlib import Path
from typing import Any

import pytest

from useshards import AsyncShard, Shard
from useshards._capture import OutputCapture
from useshards._config import DEFAULT_MAX_RESPONSE_BYTES, PLAIN_WARNING, resolve
from useshards._wire import STDERR, STDOUT
from useshards.errors import (
    APIError,
    CheckpointIncompatibleError,
    CheckpointLockedSessionError,
    CommandNotStartedError,
    ConfigurationError,
    ConflictError,
    NotFoundError,
    ServerError,
    UnsupportedError,
    api_error,
    failure_error,
)

ENV = {"SHARD_REMOTE": "https://shard.example.com", "SHARD_API_KEY": " shard_env "}


def test_env_defaults() -> None:
    settings = resolve(None, None, None, env=ENV)
    assert (settings.base_url, settings.api_key, settings.verify) == (
        "https://shard.example.com:443",
        "shard_env",
        True,
    )


def test_explicit_beats_env() -> None:
    settings = resolve("https://[::1]:8443/", "shard_arg", None, env=ENV)
    assert (settings.base_url, settings.api_key) == ("https://[::1]:8443", "shard_arg")


def test_repr_hides_the_key() -> None:
    assert "shard_env" not in repr(resolve(None, None, None, env=ENV))


@pytest.mark.parametrize(
    ("remote", "reason"),
    [
        ("ftp://shard.example.com", "must be an http or https URL"),
        ("https://", "must be an http or https URL"),
        ("https://shard.example.com/v0", "only a scheme, a host and a port"),
        ("https://user@shard.example.com", "only a scheme, a host and a port"),
        ("https://shard.example.com:99999", "not a number from 0 to 65535"),
    ],
)
def test_remote_refused(remote: str, reason: str) -> None:
    with pytest.raises(ConfigurationError, match=reason):
        resolve(remote, "k", None, env={})


# A broken bracketed host raised a bare ValueError that quoted part of the value, or became port 80 (SHARD-631).
@pytest.mark.parametrize("remote", ["http://[::1", "https://[::1", "http://[", "http://[zz]:80", "http://[::1]x"])
@pytest.mark.parametrize("source", ["remote", "SHARD_REMOTE"])
def test_a_broken_host_is_refused(remote: str, source: str) -> None:
    arg, env = (remote, {}) if source == "remote" else (None, {"SHARD_REMOTE": remote})
    with pytest.raises(ConfigurationError, match=f"^{source} must be an http or https URL with a host") as caught:
        resolve(arg, "k", None, env=env)
    assert remote not in str(caught.value)
    assert "zz" not in str(caught.value)


def test_no_remote() -> None:
    with pytest.raises(ConfigurationError, match="no remote"):
        resolve(None, "k", None, env={})


@pytest.mark.parametrize(
    ("remote", "base_url"),
    [
        ("http://shard.example.com", "http://shard.example.com:80"),
        ("http://127.0.0.1:8080/", "http://127.0.0.1:8080"),
        ("https://shard.example.com", "https://shard.example.com:443"),
    ],
)
def test_either_scheme_takes_its_port(remote: str, base_url: str) -> None:
    settings = resolve(remote, "k", None, env={})
    assert (settings.base_url, settings.plain, settings.verify) == (base_url, remote.startswith("http:"), True)


@pytest.mark.parametrize(
    ("ca_file", "env", "source"), [("ca.pem", {}, "ca_file"), (None, {"SHARD_CA_FILE": "ca.pem"}, "SHARD_CA_FILE")]
)
def test_a_ca_with_http_is_refused(ca_file: str | None, env: dict[str, str], source: str) -> None:
    remote = "http://shard.example.com:80"
    reason = f"{source} applies only to an https remote, and {remote} is http; use https, or unset {source}"
    with pytest.raises(ConfigurationError) as caught:
        resolve("http://shard.example.com", "k", ca_file, env=env)
    assert str(caught.value) == reason


def test_http_warns_once_per_client_with_the_cli_text() -> None:
    with warnings.catch_warnings(record=True) as caught:
        warnings.simplefilter("always")
        clients = [Shard(remote, "k") for remote in ("http://127.0.0.1:1", "http://127.0.0.1:1", "https://127.0.0.1:1")]
        async_client = AsyncShard("http://127.0.0.1:1", "k")
    for client in clients:
        client.close()
    asyncio.run(async_client.aclose())
    assert [str(w.message) for w in caught] == [PLAIN_WARNING] * 3
    assert {w.filename for w in caught} == {__file__}
    assert PLAIN_WARNING == (
        "HTTP does not encrypt this connection. Use it only on localhost or through a trusted encrypted network."
    )


def test_no_key() -> None:
    with pytest.raises(ConfigurationError, match="no API key"):
        resolve(None, None, None, env={"SHARD_REMOTE": "https://shard.example.com"})


def test_key_with_a_control_character() -> None:
    with pytest.raises(ConfigurationError, match="control character") as caught:
        resolve(None, "shard_\nsecret", None, env=ENV)
    assert "secret" not in str(caught.value)


def test_missing_ca_file(tmp_path: Path) -> None:
    with pytest.raises(ConfigurationError, match="SHARD_CA_FILE: read the CA file"):
        resolve(None, None, None, env={**ENV, "SHARD_CA_FILE": str(tmp_path / "missing.pem")})


def test_refusal_by_code_then_status() -> None:
    err = api_error(404, b'{"error":{"code":"not_found","message":"no sandbox sb"}}')
    assert isinstance(err, NotFoundError)
    assert (err.status, err.code, err.message, str(err)) == (
        404,
        "not_found",
        "no sandbox sb",
        "404 not_found: no sandbox sb",
    )
    assert isinstance(
        api_error(409, b'{"error":{"code":"unsupported","message":"sysbox has no pause"}}'), UnsupportedError
    )


def test_a_checkpoint_from_another_host_is_its_own_conflict() -> None:
    body = b'{"error":{"code":"checkpoint_incompatible","message":"sandbox web cannot resume on firecracker"}}'
    err = api_error(409, body)
    assert isinstance(err, CheckpointIncompatibleError)
    assert isinstance(err, ConflictError), "a caller that catches every conflict still catches it"
    assert (err.status, err.code) == (409, "checkpoint_incompatible")
    assert isinstance(failure_error("checkpoint_incompatible", "m"), CheckpointIncompatibleError)


def test_a_resume_refused_on_a_locked_mac_is_its_own_conflict() -> None:
    body = b'{"error":{"code":"checkpoint_locked_session","message":"sandbox web cannot resume on vz"}}'
    err = api_error(409, body)
    assert isinstance(err, CheckpointLockedSessionError)
    assert isinstance(err, ConflictError), "a caller that catches every conflict still catches it"
    assert not isinstance(err, CheckpointIncompatibleError)
    assert (err.status, err.code) == (409, "checkpoint_locked_session")
    assert isinstance(failure_error("checkpoint_locked_session", "m"), CheckpointLockedSessionError)


def test_refusal_that_is_not_json() -> None:
    err = api_error(502, b"<html>bad gateway</html>" + b"x" * 1000)
    assert isinstance(err, ServerError)
    assert err.message.startswith("<html>bad gateway</html>")
    assert len(err.message) == 512
    blank = api_error(418, b"")
    assert type(blank) is APIError
    assert blank.message == "an empty body"


def test_a_command_that_never_started_keeps_its_shell_code() -> None:
    body = b'{"error":{"code":"command_not_started","message":"sandbox web could not run \\"/x\\"","exit_code":126}}'
    err = api_error(422, body)
    assert isinstance(err, CommandNotStartedError)
    assert (err.exit_code, err.reason) == (126, 'sandbox web could not run "/x"')
    assert type(api_error(422, b'{"error":{"code":"command_not_started","message":"m"}}')) is APIError


def test_stream_failure_takes_the_status_of_its_code() -> None:
    err = failure_error("in_use", "another client is attached")
    assert isinstance(err, ConflictError)
    assert err.status == 409
    assert isinstance(failure_error("no_such_code", "m"), ServerError)
    assert failure_error("timeout", "the provider did not answer").status == 504
    limit = failure_error("exec_limit", "sandbox web runs 32 execs")
    assert (type(limit), limit.status) == (APIError, 429)
    held = failure_error("connection_limit", "the token holds 1024 connections")
    assert (type(held), held.status) == (APIError, 429)


def test_capture_keeps_the_newest_bytes_across_streams() -> None:
    capture = OutputCapture(5)
    capture.add(STDOUT, b"abc")
    capture.add(STDERR, b"de")
    capture.add(STDOUT, b"fg")
    assert capture.output() == (b"cfg", b"de")
    capture.add(STDERR, b"0123456789")
    assert capture.output() == (b"", b"56789")


def test_capture_off_and_refused() -> None:
    capture = OutputCapture(0)
    capture.add(STDOUT, b"abc")
    assert capture.output() == (b"", b"")
    with pytest.raises(ValueError, match="0 or more"):
        OutputCapture(-1)


def test_capture_holds_the_bytes_kept_not_a_flood_of_chunks() -> None:
    tracemalloc.start()
    try:
        capture = OutputCapture(8 * 1024 * 1024)
        for i in range(300_000):
            capture.add(STDOUT if i % 2 == 0 else STDERR, bytes([i % 256]))
        held, _ = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    # A tuple and a bytes object per chunk would hold about 30 MB.
    assert held < 8 * 1024 * 1024, f"the capture holds {held} bytes"
    out, err = capture.output()
    assert (len(out), len(err), out[1], err[1]) == (150_000, 150_000, 2, 3)


def test_capture_keeps_exactly_the_newest_bytes_over_many_chunks() -> None:
    capture = OutputCapture(70_000)
    sent = b""
    for i in range(3000):
        chunk = bytes([97 + i % 26]) * (1 + (i * 7919) % 200)
        sent += chunk
        capture.add(STDOUT, chunk)
    assert capture.output() == (sent[-70_000:], b"")


def test_max_response_bytes_takes_a_whole_number_of_1_or_more() -> None:
    assert resolve(None, None, None, env=ENV).max_response_bytes == DEFAULT_MAX_RESPONSE_BYTES == 64 * 1024 * 1024
    assert resolve(None, None, None, env=ENV, max_response_bytes=1).max_response_bytes == 1
    refused: list[Any] = [0, -1, 1.5, True, "1"]
    for value in refused:
        with pytest.raises(ConfigurationError, match="^max_response_bytes must be a whole number of 1 or more$"):
            resolve(None, None, None, env=ENV, max_response_bytes=value)
    with pytest.raises(ConfigurationError, match="max_response_bytes"):
        Shard("https://shard.example.com", "k", max_response_bytes=0)


def test_capture_lets_go_of_spent_runs_when_each_trim_ends_mid_run() -> None:
    capture = OutputCapture(5)
    for i in range(20_000):
        capture.add(STDOUT if i % 2 == 0 else STDERR, b"ab")
    assert len(capture._runs) < 3000
    assert capture.output() == (b"ab", b"bab")
