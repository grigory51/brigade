import { AppBridge, PostMessageTransport } from "@modelcontextprotocol/ext-apps/app-bridge";

const frame = document.querySelector("iframe");
const bridge = new AppBridge(null, { name: "Brigade", version: "1" }, {
  openLinks: {}, serverTools: {},
}, {hostContext: {theme: matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light", displayMode: "inline"}});
const params = new URLSearchParams(location.search);
const empty = !params.has("project");
const added = { path: "README.md", index: "A", worktree: " " };
const patch = "diff --git a/README.md b/README.md\nnew file mode 100644\n--- /dev/null\n+++ b/README.md\n@@ -0,0 +1 @@\n+# Earthquake monitor\n";
const sha = "26cae6d9a1f0100ff377f8133a253912735a92dd";
const commit = { kind: "commit", oid: sha, message: "Add map", author: {name:"Lena"}, parents: [] };
const state = {schemaVersion: 1, revision: 1, projectPath: empty ? "." : "quakes", results: empty ? [] : [
  {kind: "web", name: "Карта землетрясений", url: "https://preview.example.org/?id=123"},
  {kind: "terminal", name: "Следить за событиями", command:{argv:["npm","run","watch"],cwd:"quakes"}},
]};
const entries = (path, names) => names.map(name => ({
  path: path + "/" + name.replace(/\/$/, ""), directory: name.endsWith("/"), name: name.replace(/\/$/, ""),
  symlink: false, size: "20", modifiedAt: "0",
}));
const goals = window.goals = [];
function goalAction({ action, id, text, projectPath }) {
  let goal = goals.find(g => g.id === id);
  if (action === "create") {
    id = crypto.randomUUID();
    goal = {id, objective:text, projectPath, status:"running", worktree:".brigade/coder/worktrees/session/"+id, messages:[]};
    goals.unshift(goal);
  }
  if (action === "prompt") {
    if (goal.status === "running") goal.pending = text;
    else {
      goal.status = "running";
      goal.messages.push({role:"user", text});
    }
  }
  if (action === "stop") goal.status = "stopped";
  if (action === "finish") goal.status = "done";
  if (action === "archive") {
    goals.splice(goals.indexOf(goal), 1);
    goal = undefined;
  }
  if (action === "decide") delete goal.permission;
  return {goals:goals.filter(g=>g.projectPath===projectPath), selected:goal?.id};
}
const data = window.data = {
  "coder.state": state,
  "brigade.coding.goals": goalAction,
  "brigade.openResult": {opened: true},
  "brigade.appendPrompt": {appended: true},
  "brigade.workspace.list": ({path}) => ({entries: empty ? [] : entries(path, path === "quakes" ? ["src/", "README.md","package.json",".git/",".brigade/"] : ["main.ts","data.ts"]),nextPageToken:""}),
  "brigade.workspace.read": ({path}) => ({text: path.endsWith(".md") ? "# Earthquake monitor" : "export const radius = 6371;",binary:false,truncated:false}),
  "coder.changes": { status: empty ? "not_repository" : "ready", files: empty ? [] : [added, {path:"src/main.ts",index:"M",worktree:"M"},{path:"src/data.ts",index:"?",worktree:"?"}],diff:patch,warnings:[] },
  "coder.git_diff": ({path}) => ({path,patch:patch.replaceAll("README.md",path),head:{kind:"working-tree"}}),
  "coder.git_history": {commits:empty ? [] : [commit], refs:[],head:sha,hasMore:false},
  "coder.git_details": {commit,refs:[],changes:[{path:"README.md",kind:"added",additions:1,deletions:0}]},
  "brigade.coding.getCI": {provider:"github",repository:"lab/quakes",commitSha:sha,fetchedAt:String(Date.now()),runs:[
    {name:"Build",status:"completed",ref:"main",conclusion:"failure",jobs:[{name:"lint",status:"completed",conclusion:"success"},{name:"test",status:"completed",conclusion:"failure",url:"https://github.com/"}]},
  ]},
};
window.calls = [];
bridge.oncalltool = async ({name, arguments: args}) => {
  window.calls.push({name, args});
  const reply = typeof data[name] === "function" ? data[name](args) : data[name];
  await new Promise(resolve => setTimeout(resolve, window.delay ?? 60));
  if (!reply) throw new Error(name);
  return {content: [], structuredContent: reply, isError: !!reply.error};
};
bridge.oninitialized = async () => {
  await bridge.sendToolInput({arguments:{}});
  await bridge.sendToolResult({content: [], structuredContent: state});
  await bridge.sendToolResult({content: [], structuredContent:{brigadeHost:{appendPrompt:true,openResult:true,coding:{getCI:true,goals:true}}}});
};
await bridge.connect(new PostMessageTransport(frame.contentWindow, frame.contentWindow));
frame.srcdoc = await fetch("/panel").then(response => response.text());
