// SPDX-License-Identifier: MIT
// @ts-check
import { getCustomer, getOrder } from "app:shop";

/** @param {{ orderId: string }} args */
export async function discount({ orderId }) {
  const order = await getOrder({ id: orderId });
  const customer = await getCustomer({ id: order.customerId });
  const large = order.totalCents >= 10000;
  if (customer.tier === "gold") {
    return { percent: large ? 15 : 10, reason: `gold customer ${customer.name}${large ? ", order over $100" : ""}` };
  }
  return large
    ? { percent: 5, reason: `order over $100 from ${customer.name}` }
    : { percent: 0, reason: `${customer.tier} customer ${customer.name}` };
}
