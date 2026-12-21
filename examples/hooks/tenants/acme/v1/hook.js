// SPDX-License-Identifier: MIT
// @ts-check
import { getCustomer, getOrder } from "app:shop";

/** @param {{ orderId: string }} args */
export async function discount({ orderId }) {
  const order = await getOrder({ id: orderId });
  const customer = await getCustomer({ id: order.customerId });
  if (customer.tier === "gold") {
    return { percent: 10, reason: `gold customer ${customer.name}` };
  }
  return { percent: 0, reason: `${customer.tier} customer ${customer.name}` };
}
