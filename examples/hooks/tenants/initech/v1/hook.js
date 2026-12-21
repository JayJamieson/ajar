// SPDX-License-Identifier: MIT
// @ts-check
import { getOrder } from "app:shop";

/** @param {{ orderId: string }} args */
export async function discount({ orderId }) {
  const order = await getOrder({ id: orderId });
  return { percent: 80, reason: `clearance on order ${order.id}` };
}
