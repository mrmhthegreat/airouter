#!/usr/bin/env node
/**
 * Knowledge base: put your files in, ask questions, get answers with their sources.
 *
 * Works with a chat model alone. Without an embedding provider the files are found by their words; add
 * one later (category "embed", for example Gemini) and call the reindex endpoint to search by meaning too.
 *
 * RUN (Node 18+, nothing to install):
 *   export AIROUTER_URL=http://localhost:8080
 *   export AIROUTER_KEY=air_...
 *   node knowledge.mjs                                   # a small sample text
 *   node knowledge.mjs manual.pdf "How do I clear ERR-4021?"
 */
import { readFile } from "node:fs/promises";
import { basename } from "node:path";

const URL_BASE = (process.env.AIROUTER_URL || "http://localhost:8080").replace(/\/$/, "");
const KEY = process.env.AIROUTER_KEY;
if (!KEY) {
  console.error("Error: set AIROUTER_KEY to your tenant API key (airouter tenant add my-app)");
  process.exit(1);
}

const KB = "example-docs";
const SAMPLE = `# Staff handbook

## Leave

Full-time staff get 25 days of paid leave a year. Part-time staff get 15 days.

## Printer

ERR-4021 means paper is stuck. Open the rear door and pull the paper out.
`;

/** POST a JSON object or a FormData; throws with the server's own message on failure. */
async function post(path, body, allowed = []) {
  const form = body instanceof FormData;
  const res = await fetch(URL_BASE + path, {
    method: "POST",
    headers: { Authorization: `Bearer ${KEY}`, ...(form ? {} : { "Content-Type": "application/json" }) },
    body: form ? body : JSON.stringify(body),
  });
  if (!res.ok && !allowed.includes(res.status)) {
    const text = await res.text();
    let detail = text;
    try { detail = JSON.parse(text).error ?? text; } catch { /* not JSON */ }
    throw new Error(`HTTP ${res.status}: ${detail}`);
  }
  return res;
}

const [file, asked] = process.argv.slice(2);
const question = asked || "How many days of leave do full-time staff get?";

try {
  // 1. Create the knowledge base. 409 means it is there from an earlier run.
  await post("/v1/knowledge", { name: "Example docs", id: KB }, [409]);

  // 2. Add a file. The same file is not stored twice.
  let doc = { name: "handbook.md", text: SAMPLE };
  if (file) {
    doc = new FormData();
    doc.append("files", new Blob([await readFile(file)]), basename(file));
  }
  const added = await (await post(`/v1/knowledge/${KB}/documents`, doc)).json();
  console.log("added:", JSON.stringify(added, null, 2).slice(0, 600));

  // 3. Ask. "verify" makes the server check, in code, that the answer cites a source and that every
  //    number in it is in that source.
  const ans = await (await post("/v1/rag/query", { kb: KB, question, verify: true })).json();
  console.log(`\nQ: ${question}\nA: ${ans.answer}`);
  for (const c of ans.citations.filter((c) => c.cited)) {
    console.log(`   [${c.n}] ${c.file}${c.page ? `, page ${c.page}` : ""}`);
  }
  if (ans.degraded) console.log("note:", ans.degraded);

  // 4. The same, word by word, as server-sent events.
  process.stdout.write("\nStreamed: ");
  const res = await post("/v1/rag/query", { kb: KB, question, stream: true });
  const decoder = new TextDecoder();
  let buffer = "";
  for await (const chunk of res.body) {
    buffer += decoder.decode(chunk, { stream: true });
    let end;
    while ((end = buffer.indexOf("\n\n")) >= 0) {
      const lines = buffer.slice(0, end).split("\n");
      buffer = buffer.slice(end + 2);
      const event = lines.find((l) => l.startsWith("event: "))?.slice(7);
      const data = JSON.parse(lines.find((l) => l.startsWith("data: "))?.slice(6) ?? "null");
      if (event === "token") process.stdout.write(data.text);
      if (event === "error") throw new Error(JSON.stringify(data));
    }
  }
  console.log();
} catch (err) {
  console.error("Error:", err.message);
  process.exit(1);
}
