// Локальная проверка singlefile в том же sandbox, что и у MCP App. Сеть и workspace не нужны.
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
import { build } from "esbuild";

const port = Number(process.argv[2] ?? 5194);
const host = await build({ entryPoints: [new URL("host.js", import.meta.url).pathname], bundle: true, write: false, format: "esm" });
createServer(async (req, res) => {
  res.setHeader("Cache-Control", "no-store");
  if (req.url === "/host.js") {
    res.setHeader("Content-Type", "text/javascript");
    return res.end(host.outputFiles[0].text);
  }
  res.setHeader("Content-Type", "text/html; charset=utf-8");
  if (req.url === "/panel") {
    try { res.end(await readFile(new URL("../dist/index.html", import.meta.url))); }
    catch { res.writeHead(503).end("Сначала запустите npm run build"); }
    return;
  }
  res.end(`<!doctype html><html lang="ru"><title>Brigade Coder</title>
  <style>body{margin:0}iframe{display:block;width:100%;height:100dvh;border:0}</style>
  <iframe sandbox="allow-scripts allow-forms allow-downloads" title="Coder"></iframe>
  <script type="module" src="/host.js"></script></html>`);
}).listen(port, "127.0.0.1", () => console.log("http://127.0.0.1:" + port));
