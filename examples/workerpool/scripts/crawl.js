// SPDX-License-Identifier: MIT
// @ts-check
import * as go from "ajar:go";
import { fetchPage } from "app:pages";

export async function crawl(urls) {
  const jobs = go.chan({ cap: 16 });
  const results = go.map();
  const gate = go.semaphore(4);

  async function worker() {
    for await (const url of jobs) {
      const release = await gate.acquire();
      try { results.set(url, await fetchPage({ url })); }
      finally { release(); }
    }
  }

  const workers = Array.from({ length: 8 }, worker);
  for (const url of urls) await jobs.send(url);
  jobs.close();
  await Promise.all(workers);
  return results.size;
}
