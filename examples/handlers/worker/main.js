// SPDX-License-Identifier: MIT
// @ts-check

/**
 * @typedef {{ method: string, url: string, headers: Record<string, string>, body: string }} Request
 * @typedef {{ status: number, headers?: Record<string, string>, body?: string }} Response
 */

const sandbox = crypto.randomUUID().slice(0, 8);
let calls = 0;

/**
 * @param {Request} request
 * @returns {Promise<Response>}
 */
export async function fetch(request) {
  calls++;
  const { pathname } = new URL(request.url);
  switch (pathname) {
    case "/count":
      return {
        status: 200,
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ sandbox, calls }),
      };
    case "/echo":
      return {
        status: 200,
        headers: { "content-type": request.headers["content-type"] ?? "text/plain" },
        body: request.body,
      };
    case "/throw":
      throw new Error("the /throw route always throws");
    case "/loop":
      for (;;) {}
    default:
      return { status: 404, body: `no route for ${request.method} ${pathname}` };
  }
}
