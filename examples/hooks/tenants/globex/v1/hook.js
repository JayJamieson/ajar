// SPDX-License-Identifier: MIT
// @ts-check
import { getOrder } from "app:shop";

/** @param {{ orderId: string }} args */
export async function discount({ orderId }) {
  await getOrder({ id: orderId });
  for (;;) {}
}
