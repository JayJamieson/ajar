// SPDX-License-Identifier: MIT
// @ts-check
import { distance } from "app:geo";

/**
 * @param {import("app:geo").Point} a
 * @param {import("app:geo").Point} b
 */
export async function measure(a, b) {
  return await distance({ A: a, B: b });
}
