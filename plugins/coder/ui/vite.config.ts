import Hogan from "@profoundlogic/hogan";
import { defineConfig } from "vite";
import { viteSingleFile } from "vite-plugin-singlefile";

// The MCP iframe forbids unsafe-eval. Compile only the bundled markup at build time.
const templates = {
  "generic-wrapper": '<div class="d2h-wrapper patch-document">{{{content}}}</div>',
  "line-by-line-file-diff": '<table class="patch-table"><caption class="patch-caption">{{file.newName}}</caption><colgroup><col class="patch-column--number"><col class="patch-column--number"><col class="patch-column--sign"><col></colgroup><tbody>{{{diffs}}}</tbody></table>',
  "generic-block-header": '<tr class="patch-hunk"><td class="patch-hunk__heading" colspan="4"><span class="patch-hunk__label">{{{blockHeader}}}</span></td></tr>',
  "generic-line": '<tr class="patch-line" data-kind="{{type}}"><td class="patch-number">{{line.oldNumber}}</td><td class="patch-number">{{line.newNumber}}</td><td class="patch-sign" aria-hidden="true">{{{prefix}}}</td><td class="patch-code"><span class="patch-code__text">{{{content}}}</span></td></tr>',
  "generic-empty-diff": '<tr><td class="patch-empty" colspan="4">Нет текстовых строк для сравнения · бинарный файл или изменение метаданных</td></tr>',
};

export default defineConfig({
  plugins: [{
    name: "patch-templates",
    resolveId(id) { if (id === "virtual:patch-templates") return "\0" + id; },
    load(id) {
      if (id !== "\0virtual:patch-templates") return;
      const compiled = Object.entries(templates).map(([name, text]) =>
        JSON.stringify(name) + ":new Hogan.Template(" + Hogan.compile(text, { asString: true }) + ")");
      return 'import * as Hogan from "@profoundlogic/hogan"; export default {' + compiled.join(",") + '}';
    },
  }, viteSingleFile()],
  resolve: { preserveSymlinks: true },
});
