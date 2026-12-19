from __future__ import annotations

import os

from useshards import ConflictError, InvalidRequestError, NotFoundError, SandboxSecret

from .._shared import equal, ok
from .harness import AsyncContext, Check, rejects

DESTINATIONS = ("api.example.com",)


def value() -> str:
    return f"suite-value-{os.urandom(8).hex()}"


async def set_list_remove(ctx: AsyncContext) -> None:
    name = ctx.variable("secret")
    secret = value()
    await ctx.secret(name, secret, DESTINATIONS)
    listed = await ctx.shard.secrets.list()
    entry = next((each for each in listed.secrets if each.name == name), None)
    if entry is None:
        raise AssertionError("list holds the secret")
    equal(entry.destinations, DESTINATIONS)
    equal(entry.placeholder, f"mock-{name}")
    ok(entry.updated_at.tzinfo is not None, f"updated_at {entry.updated_at} carries its zone")
    ok(secret not in repr(listed), "a list never carries a value")
    await ctx.shard.secrets.set(name, value=f"{secret}-rotated", destinations=DESTINATIONS)
    rotated = next((each for each in (await ctx.shard.secrets.list()).secrets if each.name == name), None)
    equal(rotated.placeholder if rotated is not None else None, f"mock-{name}", "a rotation keeps the placeholder")
    await ctx.shard.secrets.remove(name)
    ok(all(each.name != name for each in (await ctx.shard.secrets.list()).secrets), "list drops the secret")
    await rejects(NotFoundError, lambda: ctx.shard.secrets.remove(name))


async def grant_ungrant(ctx: AsyncContext) -> None:
    name = ctx.variable("grant")
    secret = value()
    await ctx.secret(name, secret, DESTINATIONS)
    sandbox = await ctx.create()
    await rejects(ConflictError, lambda: ctx.shard.secrets.grant(sandbox, name))
    await sandbox.stop()
    await ctx.shard.secrets.grant(sandbox, name)
    equal((await sandbox.inspect()).secrets, (name,))
    await sandbox.start()
    printed = await sandbox.exec(f"printenv {name}")
    equal(printed.stdout, f"mock-{name}\n", "the guest holds the placeholder")
    ok(secret not in printed.stdout, "the guest never holds the value")
    await rejects(ConflictError, lambda: ctx.shard.secrets.remove(name))
    await sandbox.stop()
    await ctx.shard.secrets.ungrant(sandbox, name)
    equal((await sandbox.inspect()).secrets, ())
    await sandbox.start()
    equal((await sandbox.exec(f"printenv {name}")).exit_code, 1, "an ungrant takes the placeholder back")
    holder = await ctx.create(secrets=[name])
    equal((await holder.exec(f"printenv {name}")).stdout, f"mock-{name}\n", "a create grants it too")


async def every_host(ctx: AsyncContext) -> None:
    name = ctx.variable("anywhere")
    secret = value()
    await ctx.secret(name, secret, ("*",))
    entry = next((each for each in (await ctx.shard.secrets.list()).secrets if each.name == name), None)
    if entry is None:
        raise AssertionError("list holds the secret")
    equal(entry.destinations, ("*",), "list says the value goes to every host")
    rotated = await ctx.shard.secrets.set(name, value=f"{secret}-rotated")
    equal(rotated.destinations, ("*",), "a rotation keeps every host")
    await rejects(
        InvalidRequestError,
        lambda: ctx.shard.secrets.set(ctx.variable("mixed"), value=secret, destinations=("*", *DESTINATIONS)),
    )
    listed = await ctx.shard.secrets.set(name, value=secret, destinations=DESTINATIONS)
    equal(listed.destinations, DESTINATIONS, "a set with hosts replaces every host")


async def per_sandbox(ctx: AsyncContext) -> None:
    variable = ctx.variable("shared")
    placeholder = f"suite_placeholder_{os.urandom(4).hex()}"
    first, second, live = ctx.variable("first"), ctx.variable("second"), ctx.variable("live")
    for name in (first, second):
        await ctx.secret(name, value(), DESTINATIONS, placeholder=placeholder)
    await ctx.secret(live, value(), DESTINATIONS)
    a = await ctx.create(secrets=[first], secret_env={first: variable})
    b = await ctx.create(secrets=[second], secret_env={second: variable})
    for sandbox in (a, b):
        printed = await sandbox.exec(f"printenv {variable}")
        equal(printed.stdout, f"{placeholder}\n", "each sandbox holds the shared placeholder in the shared variable")
    equal((await a.exec(f"printenv {first}")).exit_code, 1, "the secret's own name stays unset")
    equal((await a.inspect()).secret_env, {first: variable})
    await rejects(InvalidRequestError, lambda: ctx.shard.secrets.grant(a, second, no_env=True))
    await rejects(ConflictError, lambda: ctx.shard.secrets.grant(a, live, env=ctx.variable("other")))
    granted = await ctx.shard.secrets.grant(a, live, no_env=True)
    equal((granted.secrets, granted.secret_env.get(live)), ((first, live), ""), "a live grant with no variable")
    equal((await a.exec(f"printenv {live}")).exit_code, 1, "a grant with no variable sets none")
    equal((await ctx.shard.secrets.ungrant(a, live)).secrets, (first,))


async def sandbox_owned(ctx: AsyncContext) -> None:
    name, variable, live = ctx.variable("owned"), ctx.variable("owned_env"), ctx.variable("live")
    placeholder = f"suite_placeholder_{os.urandom(4).hex()}"

    def spec() -> SandboxSecret:
        return SandboxSecret(name, value(), destinations=DESTINATIONS, placeholder=placeholder, env=variable)

    a = await ctx.create(sandbox_secrets=[spec()])
    b = await ctx.create(sandbox_secrets=[spec()])
    for sandbox in (a, b):
        printed = await sandbox.exec(f"printenv {variable}")
        equal(printed.stdout, f"{placeholder}\n", "two sandboxes own one name and one placeholder")
    equal((await a.inspect()).sandbox_secrets, (name,))
    rotated_value = value()
    rotated = await ctx.shard.sandbox_secrets.set(a, name, value=rotated_value)
    equal((rotated.owner, rotated.placeholder, rotated.env), ("sandbox", placeholder, variable), "a live rotation")
    await ctx.shard.sandbox_secrets.set(a, live, value=value(), destinations=DESTINATIONS, no_env=True)
    listed = await ctx.shard.sandbox_secrets.list(a)
    owned = {each.name: each for each in listed}
    equal((owned[name].no_env, owned[live].no_env, {each.owner for each in listed}), (False, True, {"sandbox"}))
    ok(rotated_value not in repr(listed), "a list never carries a value")
    await rejects(
        ConflictError,
        lambda: ctx.shard.sandbox_secrets.set(a, ctx.variable("late"), value=value(), destinations=DESTINATIONS),
    )
    await rejects(
        InvalidRequestError,
        lambda: ctx.shard.sandbox_secrets.set(a, "not-a-name", value=value(), destinations=DESTINATIONS),
    )
    await rejects(
        NotFoundError,
        lambda: ctx.shard.sandbox_secrets.set(ctx.variable("missing"), name, value=value(), destinations=DESTINATIONS),
    )
    equal((await ctx.shard.sandbox_secrets.remove(a, live)).sandbox_secrets, (name,), "a no_env secret leaves live")
    equal((await ctx.shard.sandbox_secrets.remove(a, live)).sandbox_secrets, (name,), "a second remove is a no-op")
    await a.stop()
    await a.start()
    equal((await a.exec(f"printenv {variable}")).stdout, f"{placeholder}\n", "the secret survives a stop and start")


CHECKS = [
    Check("secrets.set_list_remove", set_list_remove),
    Check("secrets.grant_ungrant", grant_ungrant),
    Check("secrets.every_host", every_host),
    Check("secrets.per_sandbox", per_sandbox),
    Check("secrets.sandbox_owned", sandbox_owned),
]
