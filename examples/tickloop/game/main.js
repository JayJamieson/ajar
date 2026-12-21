// SPDX-License-Identifier: MIT
// @ts-check
import { spawn } from "game:world";

let wave = 0;

/** @param {{ dt: number }} frame */
export async function update({ dt }) {
  if (performance.now() > (wave + 1) * 5000) {
    await spawn({ kind: "slime", x: Math.floor(Math.random() * 10), wave: ++wave });
  }
}
