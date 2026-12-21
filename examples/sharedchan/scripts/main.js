// SPDX-License-Identifier: MIT
// @ts-check
import { inbox } from "ajar:go/granted";

/** @param {{ id: number }} doc */
export async function onSave(doc) {
  await inbox.send({ kind: "saved", id: doc.id });
}
