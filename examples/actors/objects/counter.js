// SPDX-License-Identifier: MIT
// @ts-check
import * as storage from "app:storage";

// A module global is a cache that dies with the sandbox. This one names the
// sandbox, so a caller can see when the object has been rebuilt.
const sandbox = crypto.randomUUID();

async function count() {
  return (await storage.get({ key: "count" })) ?? 0;
}

export async function increment() {
  const n = (await count()) + 1;
  await storage.put({ key: "count", value: n });
  return n;
}

export function get() {
  return count();
}

export function spin() {
  for (;;) {}
}

/** @param {{ ms: number }} args */
export async function scheduleReset({ ms }) {
  await storage.setAlarm({ delayMs: ms });
}

export async function alarm() {
  await storage.remove({ key: "count" });
}

export function sandboxId() {
  return sandbox;
}
