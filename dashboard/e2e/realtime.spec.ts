// Needs `npm ci` in test/e2e/realtime first.
import { test, expect, type Browser, type Page } from "@playwright/test";
import { createRequire } from "node:module";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const nodeRequire = createRequire(resolve(here, "../../test/e2e/realtime/package.json"));
const { createClient } = nodeRequire("@supabase/supabase-js");

type Msg = { id: number; body: string };
type Tab = Page & { uid: string };
const rt = (page: Page) => ({
  state: () => page.evaluate(() => (window as any).rt.state()),
  events: () => page.evaluate(() => (window as any).rt.events as any[]),
});

let seq = 0;
const unique = (n: string) => `${n}-${Date.now()}-${seq++}`;

async function openTab(browser: Browser, name: string, opts: { gateway?: number; vsn?: string } = {}): Promise<Tab> {
  const page = (await browser.newPage()) as Tab;
  await page.goto("/__app/");
  page.uid = await page.evaluate(
    ([email, o]) => (window as any).rt.signIn(email, "pw-123456", o),
    [`${unique(name)}@example.com`, opts] as const,
  );
  return page;
}

async function joinRoom(page: Page, room: string, name: string, replaySinceMs?: number) {
  await page.evaluate(([r, s]) => (window as any).rt.join(r, s === undefined ? {} : { replaySinceMs: s }), [room, replaySinceMs] as const);
  await expect.poll(async () => (await rt(page).state()).status, { timeout: 30_000 }).toBe("SUBSCRIBED");
  await page.evaluate((n) => (window as any).rt.track(n), name);
}

const presenceNames = async (page: Page) =>
  Object.values((await rt(page).state()).presence as Record<string, string[]>).flat().sort();

async function pair(browser: Browser, opts: { a?: object; b?: object } = {}) {
  const a = await openTab(browser, "a", opts.a);
  const b = await openTab(browser, "b", opts.b);
  const room = await a.evaluate((n) => (window as any).rt.createRoom(n), unique("room"));
  await joinRoom(a, room, "ada");
  await joinRoom(b, room, "bob");
  await expect.poll(() => presenceNames(a)).toEqual(["ada", "bob"]);
  await expect.poll(() => presenceNames(b)).toEqual(["ada", "bob"]);
  return { a, b, room };
}

const bodies = async (page: Page) => ((await rt(page).state()).messages as Msg[]).map((m) => m.body);
const kill = (page: Page, name: string) => page.request.post(`/__ctl/kill?name=${name}`);
const restart = (page: Page, name: string) => page.request.post(`/__ctl/restart?name=${name}`);

test("browser and node clients see each other", async ({ browser }) => {
  const a = await openTab(browser, "a");
  const room = await a.evaluate((n) => (window as any).rt.createRoom(n), unique("room"));
  await joinRoom(a, room, "ada");

  const info = await (await a.request.get("/__ctl/info")).json();
  const node = createClient(new URL(a.url()).origin, info.key, { auth: { persistSession: false, autoRefreshToken: false } });
  const { data, error } = await node.auth.signUp({ email: `${unique("node")}@example.com`, password: "pw-123456" });
  expect(error).toBeNull();
  const got: string[] = [];
  const typed: string[] = [];
  const ch = node
    .channel(`room:${room}`, { config: { private: true, presence: { key: data.user.id } } })
    .on("postgres_changes", { event: "INSERT", schema: "public", table: "messages", filter: `room_id=eq.${room}` }, (p: any) => got.push(p.new.body))
    .on("broadcast", { event: "typing" }, ({ payload }: any) => typed.push(payload.user));
  try {
    await new Promise<void>((resolve, reject) => ch.subscribe((s: string, e?: Error) => (s === "SUBSCRIBED" ? resolve() : e && reject(e))));
    await ch.track({ name: "node" });
    await expect.poll(() => presenceNames(a)).toEqual(["ada", "node"]);

    await node.from("messages").insert({ room_id: room, body: "from node", author_id: data.user.id });
    await expect.poll(() => bodies(a)).toEqual(["from node"]);

    await a.evaluate(() => (window as any).rt.send("from tab"));
    await a.evaluate(() => (window as any).rt.typing());
    await expect.poll(() => got).toEqual(["from node", "from tab"]);
    await expect.poll(() => typed).toEqual([a.uid]);
  } finally {
    await node.removeAllChannels();
  }
});

test("two tabs chat: insert in tab A appears in tab B via postgres_changes", async ({ browser }) => {
  const { a, b } = await pair(browser);
  await a.evaluate(() => (window as any).rt.send("hello bob"));
  await b.evaluate(() => (window as any).rt.send("hi ada, héllo 🚀"));
  await expect.poll(() => bodies(b)).toEqual(["hello bob", "hi ada, héllo 🚀"]);
  await expect.poll(() => bodies(a)).toEqual(["hello bob", "hi ada, héllo 🚀"]);
});

test("a message from another room is not delivered", async ({ browser }) => {
  const { a, b } = await pair(browser);
  const other = await a.evaluate((n) => (window as any).rt.createRoom(n), unique("other"));
  const c = await openTab(browser, "c");
  await joinRoom(c, other, "cy");
  await c.evaluate(() => (window as any).rt.send("elsewhere"));
  await expect.poll(() => bodies(c)).toEqual(["elsewhere"]);
  await a.evaluate(() => (window as any).rt.send("marker"));
  await expect.poll(() => bodies(b)).toEqual(["marker"]);
  expect(await bodies(a)).toEqual(["marker"]);
});

test("typing broadcast reaches the other tab and not the sender", async ({ browser }) => {
  const { a, b } = await pair(browser);
  await a.evaluate(() => (window as any).rt.typing());
  await expect.poll(async () => (await rt(b).state()).typing).toEqual([a.uid]);
  await a.evaluate(() => (window as any).rt.send("marker"));
  await expect.poll(() => bodies(a)).toEqual(["marker"]);
  expect((await rt(a).state()).typing).toEqual([]);
});

test("presence lists both tabs; closing tab B shows leave within 2 s", async ({ browser }) => {
  const { a, b } = await pair(browser);
  const bUid = b.uid;
  await b.close();
  await expect.poll(() => presenceNames(a), { timeout: 2000 }).toEqual(["ada"]);
  const leaves = (await rt(a).events()).filter((e) => e.type === "leave");
  expect(leaves.map((e) => e.key)).toEqual([bUid]);
});

test("announcement via rpc arrives with meta.id and is replayed for a late joiner", async ({ browser }) => {
  const { a, b, room } = await pair(browser);
  await a.evaluate((r) => (window as any).rt.announce(r, "maintenance at noon"), room);
  await expect.poll(async () => (await rt(b).state()).announcements).toHaveLength(1);
  const [live] = (await rt(b).state()).announcements;
  expect(live.text).toBe("maintenance at noon");
  expect(live.id).toBeTruthy();
  expect(live.replayed).toBe(false);

  const late = await openTab(browser, "late");
  await joinRoom(late, room, "late");
  await expect.poll(async () => (await rt(late).state()).announcements).toHaveLength(1);
  const [replayed] = (await rt(late).state()).announcements;
  expect(replayed).toEqual({ text: "maintenance at noon", id: live.id, replayed: true });
});

test("a joiner with an empty replay window gets no old announcement", async ({ browser }) => {
  const { a, room } = await pair(browser);
  await a.evaluate((r) => (window as any).rt.announce(r, "old news"), room);
  const late = await openTab(browser, "late");
  await joinRoom(late, room, "late", -60_000);
  await a.evaluate((r) => (window as any).rt.announce(r, "marker"), room);
  await expect.poll(async () => (await rt(late).state()).announcements.map((x: { text: string }) => x.text)).toEqual(["marker"]);
});

test("delete in tab A removes the message in tab B (old has id only)", async ({ browser }) => {
  const { a, b } = await pair(browser);
  await a.evaluate(() => (window as any).rt.send("oops"));
  await expect.poll(() => bodies(b)).toEqual(["oops"]);
  const [{ id }] = (await rt(b).state()).messages as Msg[];
  await a.evaluate((i) => (window as any).rt.deleteMessage(i), id);
  await expect.poll(() => bodies(b)).toEqual([]);
  const del = (await rt(b).events()).find((e) => e.type === "delete");
  expect(del.old).toEqual({ id });
});

test("vsn 1.0.0 tab interoperates with vsn 2.0.0 tab", async ({ browser }) => {
  const { a, b } = await pair(browser, { b: { vsn: "1.0.0" } });
  await a.evaluate(() => (window as any).rt.send("from v2"));
  await b.evaluate(() => (window as any).rt.send("from v1"));
  await b.evaluate(() => (window as any).rt.typing());
  await expect.poll(() => bodies(b)).toEqual(["from v2", "from v1"]);
  await expect.poll(() => bodies(a)).toEqual(["from v2", "from v1"]);
  await expect.poll(async () => (await rt(a).state()).typing).toEqual([b.uid]);
});

test("tab survives gateway kill -9 and resumes after reconnect", async ({ browser }) => {
  test.setTimeout(180_000);
  const { a, b } = await pair(browser, { a: { gateway: 0 }, b: { gateway: 1 } });
  try {
    await kill(a, "gw0");
    await expect
      .poll(async () => (await rt(a).events()).filter((e) => e.type === "status" && e.status === "SUBSCRIBED").length, { timeout: 120_000 })
      .toBeGreaterThanOrEqual(2);
    await expect.poll(async () => (await rt(a).state()).status).toBe("SUBSCRIBED");
    await a.evaluate(() => (window as any).rt.track("ada"));
    await expect.poll(() => presenceNames(b), { timeout: 120_000 }).toEqual(["ada", "bob"]);

    await b.evaluate(() => (window as any).rt.send("after kill, to a"));
    await a.evaluate(() => (window as any).rt.send("after kill, to b"));
    await expect.poll(() => bodies(a)).toEqual(["after kill, to a", "after kill, to b"]);
    await expect.poll(() => bodies(b)).toEqual(["after kill, to a", "after kill, to b"]);
  } finally {
    await restart(b, "gw0");
  }
});
