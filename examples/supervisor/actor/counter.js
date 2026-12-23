// SPDX-License-Identifier: MIT

// A counter actor. Its state lives in this module, so the supervisor keeps
// the last count the actor acknowledged and restores it into a new child.
let count = 0;

export function restore(n) {
  count = n;
}

export function handle(msg) {
  switch (msg) {
    case "add":
      return ++count;
    case "hang":
      for (;;) {}
    case "leak": {
      const hoard = [];
      for (;;) hoard.push(new Array(1e6).fill(count));
    }
  }
  throw new Error(`unknown message ${msg}`);
}
