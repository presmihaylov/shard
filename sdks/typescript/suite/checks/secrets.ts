import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { ConflictError, InvalidRequestError, NotFoundError } from "useshards";
import { rejects, type Check } from "../harness.js";

const destinations = ["api.example.com"];

export const checks: Check[] = [
  {
    name: "secrets.set_list_remove",
    run: async (ctx) => {
      const name = ctx.variable("secret");
      const value = `suite-value-${randomBytes(8).toString("hex")}`;
      await ctx.secret(name, { value, destinations });
      const listed = await ctx.shard.secrets.list();
      const entry = listed.secrets.find((each) => each.name === name);
      assert.ok(entry, "list holds the secret");
      assert.deepEqual(entry.destinations, destinations);
      assert.equal(entry.placeholder, `mock-${name}`);
      assert.ok(entry.updatedAt instanceof Date);
      assert.ok(!JSON.stringify(listed).includes(value), "a list never carries a value");
      await ctx.shard.secrets.set(name, { value: `${value}-rotated`, destinations });
      const rotated = (await ctx.shard.secrets.list()).secrets.find((each) => each.name === name);
      assert.equal(rotated?.placeholder, `mock-${name}`, "a rotation keeps the placeholder");
      await ctx.shard.secrets.remove(name);
      assert.ok(!(await ctx.shard.secrets.list()).secrets.some((each) => each.name === name));
      await rejects(NotFoundError, () => ctx.shard.secrets.remove(name));
    },
  },
  {
    name: "secrets.grant_ungrant",
    run: async (ctx) => {
      const name = ctx.variable("grant");
      const value = `suite-value-${randomBytes(8).toString("hex")}`;
      await ctx.secret(name, { value, destinations });
      const sandbox = await ctx.create();
      await rejects(ConflictError, () => ctx.shard.secrets.grant(sandbox, name));
      await sandbox.stop();
      await ctx.shard.secrets.grant(sandbox, name);
      assert.deepEqual((await sandbox.inspect()).secrets, [name]);
      await sandbox.start();
      const env = await sandbox.exec(`printenv ${name}`);
      assert.equal(env.stdout, `mock-${name}\n`, "the guest holds the placeholder");
      assert.ok(!env.stdout.includes(value), "the guest never holds the value");
      await rejects(ConflictError, () => ctx.shard.secrets.remove(name));
      await sandbox.stop();
      await ctx.shard.secrets.ungrant(sandbox, name);
      assert.deepEqual((await sandbox.inspect()).secrets, []);
      await sandbox.start();
      assert.equal((await sandbox.exec(`printenv ${name}`)).exitCode, 1, "an ungrant takes the placeholder back");
      const holder = await ctx.create({ secrets: [name] });
      assert.equal((await holder.exec(`printenv ${name}`)).stdout, `mock-${name}\n`, "a create grants it too");
    },
  },
  {
    name: "secrets.every_host",
    run: async (ctx) => {
      const name = ctx.variable("anywhere");
      const value = `suite-value-${randomBytes(8).toString("hex")}`;
      await ctx.secret(name, { value, destinations: ["*"] });
      const entry = (await ctx.shard.secrets.list()).secrets.find((each) => each.name === name);
      assert.deepEqual(entry?.destinations, ["*"], "list says the value goes to every host");
      const rotated = await ctx.shard.secrets.set(name, { value: `${value}-rotated` });
      assert.deepEqual(rotated.destinations, ["*"], "a rotation keeps every host");
      await rejects(InvalidRequestError, () => ctx.shard.secrets.set(ctx.variable("mixed"), { value, destinations: ["*", ...destinations] }));
      const listed = await ctx.shard.secrets.set(name, { value, destinations });
      assert.deepEqual(listed.destinations, destinations, "a set with hosts replaces every host");
    },
  },
  {
    name: "secrets.per_sandbox",
    run: async (ctx) => {
      const variable = ctx.variable("shared");
      const placeholder = `suite_placeholder_${randomBytes(4).toString("hex")}`;
      const [first, second, live] = [ctx.variable("first"), ctx.variable("second"), ctx.variable("live")];
      for (const name of [first, second]) {
        await ctx.secret(name, { value: `suite-value-${randomBytes(8).toString("hex")}`, destinations, placeholder });
      }
      await ctx.secret(live, { value: `suite-value-${randomBytes(8).toString("hex")}`, destinations });
      const a = await ctx.create({ secrets: [first], secretEnv: { [first]: variable } });
      const b = await ctx.create({ secrets: [second], secretEnv: { [second]: variable } });
      for (const sandbox of [a, b]) {
        assert.equal((await sandbox.exec(`printenv ${variable}`)).stdout, `${placeholder}\n`, "each sandbox holds the shared placeholder in the shared variable");
      }
      assert.equal((await a.exec(`printenv ${first}`)).exitCode, 1, "the secret's own name stays unset");
      assert.deepEqual((await a.inspect()).secretEnv, { [first]: variable });
      await rejects(InvalidRequestError, () => ctx.shard.secrets.grant(a, second, { noEnv: true }));
      await rejects(ConflictError, () => ctx.shard.secrets.grant(a, live, { env: ctx.variable("other") }));
      const granted = await ctx.shard.secrets.grant(a, live, { noEnv: true });
      assert.deepEqual([granted.secrets, granted.secretEnv[live]], [[first, live], ""], "a running sandbox behind the proxy takes a grant with no variable");
      assert.equal((await a.exec(`printenv ${live}`)).exitCode, 1, "a grant with no variable sets none");
      assert.deepEqual((await ctx.shard.secrets.ungrant(a, live)).secrets, [first]);
    },
  },
];
