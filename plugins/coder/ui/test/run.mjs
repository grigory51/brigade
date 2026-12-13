import { createRequire } from "node:module";
import workflow from "./workflow.mjs";

const require = createRequire(new URL("../../../../scripts/screenshots/package.json", import.meta.url));
const { chromium } = require("playwright");
const browser = await chromium.launch();
try {
  console.log(await workflow(await browser.newPage()));
} finally {
  await browser.close();
}
