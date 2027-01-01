// KeepNeuro for VS Code. It runs the kn program that is installed on this
// computer. It makes no network calls and collects no usage data.
'use strict';

const fs = require('fs');
const path = require('path');
const vscode = require('vscode');
const { findKn, run, hitRows, explainRows } = require('./lib');

const INSTALL_URL = 'https://github.com/ilkerkarakaya/keepneuro#1-install';
const SYNC_DELAY_MS = 1000;
const MOST_PATHS = 50; // more changed files than this are handled by one full pass

let kn = '';
let version = '';
let newer = ''; // a newer release of kn, if kn knows one
let status; // the status bar entry
let mcpChanged; // tells VS Code to ask for the MCP servers again
const ready = new Map(); // folder path -> true when the project is set up on this computer
const pending = new Map(); // folder path -> { paths, timer }

async function activate(context) {
  mcpChanged = new vscode.EventEmitter();
  status = vscode.window.createStatusBarItem('keepneuro', vscode.StatusBarAlignment.Right);
  status.name = 'KeepNeuro';
  const on = (d) => context.subscriptions.push(d);
  on(mcpChanged);
  on(status);
  on(vscode.commands.registerCommand('keepneuro.setUp', setUp));
  on(vscode.commands.registerCommand('keepneuro.search', search));
  on(vscode.commands.registerCommand('keepneuro.explain', explain));
  on(vscode.commands.registerCommand('keepneuro.explainFile', explainFile));
  on(vscode.workspace.onDidSaveTextDocument((d) => changed([d.uri], true)));
  on(vscode.workspace.onDidCreateFiles((e) => changed(e.files, false)));
  on(vscode.workspace.onDidDeleteFiles((e) => changed(e.files, false)));
  on(vscode.workspace.onDidRenameFiles((e) => changed(e.files.flatMap((f) => [f.oldUri, f.newUri]), false)));
  on(vscode.workspace.onDidChangeWorkspaceFolders(refresh));
  on(vscode.workspace.onDidChangeConfiguration((e) => e.affectsConfiguration('keepneuro') && refresh()));
  on(vscode.tasks.onDidEndTask((e) => e.execution.task.source === 'KeepNeuro' && refresh()));
  on({ dispose: () => pending.forEach((p) => clearTimeout(p.timer)) });
  if (vscode.lm && vscode.lm.registerMcpServerDefinitionProvider) {
    on(vscode.lm.registerMcpServerDefinitionProvider('keepneuro', {
      onDidChangeMcpServerDefinitions: mcpChanged.event,
      provideMcpServerDefinitions: mcpServers,
    }));
  }
  await refresh();
  for (const f of folders()) if (ready.get(f.uri.fsPath)) sync(f.uri.fsPath, []);
  offerRelease(context.globalState);
  return { mcpServers, offerRelease: (known) => ((newer = known), offerRelease(context.globalState)) };
}

// offerRelease tells once about each newer release of kn.
async function offerRelease(memory) {
  if (!newer || memory.get('offered') === newer) return;
  await memory.update('offered', newer);
  const yes = 'Update';
  if ((await vscode.window.showInformationMessage(`kn ${newer} is available, this computer has ${version}.`, yes)) !== yes) return;
  // A task keeps its terminal open, so the result stays readable.
  const run = new vscode.ProcessExecution(kn, ['update', '--yes']);
  await vscode.tasks.executeTask(new vscode.Task({ type: 'process' }, vscode.TaskScope.Workspace, 'Update kn', 'KeepNeuro', run));
}

const folders = () => (vscode.workspace.workspaceFolders || []).filter((f) => f.uri.scheme === 'file');

// refresh finds kn and asks it which folders are set up. A project that was
// copied or cloned has a .brain folder too, but is only used after its owner
// set it up here.
async function refresh() {
  kn = findKn(vscode.workspace.getConfiguration('keepneuro').get('path'));
  version = newer = '';
  const state = new Map();
  if (kn) {
    const [v] = await Promise.all([
      run(kn, ['version']),
      ...folders().map(async (f) => {
        const root = f.uri.fsPath;
        if (!fs.existsSync(path.join(root, '.brain'))) return;
        const s = await json(['status', '--json', '--root', root], root);
        newer = (s.value && s.value.newer_release) || newer;
        state.set(root, Boolean(s.value && s.value.trusted && s.value.index_present));
      }),
    ]);
    version = v.out.trim().replace(/^kn /, '');
  }
  ready.clear();
  state.forEach((v, k) => ready.set(k, v));
  const any = [...ready.values()].some(Boolean);
  await vscode.commands.executeCommand('setContext', 'keepneuro.ready', any);
  showStatus(any);
  mcpChanged.fire();
}

function showStatus(any) {
  const known = folders().some((f) => fs.existsSync(path.join(f.uri.fsPath, '.brain')));
  if (!known) return status.hide();
  if (any) {
    status.text = '$(search) KeepNeuro';
    status.tooltip = `Search this project (kn ${version})`;
    status.command = 'keepneuro.search';
  } else {
    status.text = kn ? '$(circle-slash) KeepNeuro: not set up' : '$(warning) KeepNeuro: kn not found';
    status.tooltip = kn ? 'Set up this project on this computer' : 'Install the kn program';
    status.command = 'keepneuro.setUp';
  }
  status.show();
}

async function json(args, cwd) {
  const r = await run(kn, args, cwd);
  try {
    return { value: JSON.parse(r.out), error: r.error };
  } catch {
    return { error: r.error || 'kn gave no answer' };
  }
}

// needKn makes sure that the program is there, or offers the install guide.
async function needKn() {
  if (!kn) await refresh();
  if (kn) return true;
  const configured = vscode.workspace.getConfiguration('keepneuro').get('path');
  const text = configured
    ? `KeepNeuro: there is no program at "${configured}". Check the keepneuro.path setting.`
    : 'KeepNeuro needs the kn program, which is not installed on this computer.';
  const guide = 'Open install guide';
  if ((await vscode.window.showWarningMessage(text, guide)) === guide) {
    await vscode.env.openExternal(vscode.Uri.parse(INSTALL_URL));
  }
  return false;
}

async function chooseFolder(list) {
  if (list.length < 2) return list[0];
  const active = vscode.window.activeTextEditor;
  const current = active && vscode.workspace.getWorkspaceFolder(active.document.uri);
  if (current && list.includes(current)) return current;
  const picked = await vscode.window.showQuickPick(
    list.map((f) => ({ label: f.name, description: f.uri.fsPath, f })),
    { placeHolder: 'Which folder?' },
  );
  return picked && picked.f;
}

// needProject returns the folder to work in. It offers the setup when there is none.
async function needProject(uri) {
  if (!(await needKn())) return undefined;
  const usable = folders().filter((f) => ready.get(f.uri.fsPath));
  if (usable.length) {
    const own = uri && vscode.workspace.getWorkspaceFolder(uri);
    return own && usable.includes(own) ? own : chooseFolder(usable);
  }
  const yes = 'Set up';
  if ((await vscode.window.showInformationMessage('KeepNeuro is not set up for this project.', yes)) === yes) await setUp();
  return undefined;
}

async function setUp() {
  if (!(await needKn())) return;
  const all = folders();
  if (!all.length) return void vscode.window.showInformationMessage('KeepNeuro: open a folder first.');
  const folder = await chooseFolder(all);
  if (!folder) return;
  const how = await vscode.window.showQuickPick(
    [
      { label: 'Share notes through Git', description: 'the .brain folder shows up in Git like your other files', args: [] },
      { label: 'Keep it on this computer', description: 'the .brain folder stays out of Git', args: ['--local'] },
    ],
    { title: `Set up KeepNeuro in ${folder.name}`, placeHolder: 'This creates a .brain folder and reads the project once' },
  );
  if (!how) return;
  const root = folder.uri.fsPath;
  const r = await vscode.window.withProgress(
    { location: vscode.ProgressLocation.Notification, title: `KeepNeuro: reading ${folder.name}` },
    () => json(['init', '--harness', 'none', '--json', '--root', root, ...how.args], root),
  );
  await refresh();
  if (r.error) return void vscode.window.showErrorMessage(`KeepNeuro: ${r.error}`);
  vscode.window.showInformationMessage(`KeepNeuro is ready. It read ${r.value.index_files} files.`);
}

async function search() {
  const folder = await needProject();
  if (!folder) return;
  const query = await vscode.window.showInputBox({ title: `Search ${folder.name}`, prompt: 'Words or a question', placeHolder: 'maximum input voltage' });
  if (query && query.trim()) await find(folder, query.trim());
}

async function find(folder, query) {
  const root = folder.uri.fsPath;
  // "--" keeps a query that starts with a dash from being read as an option.
  const r = await json(['recall', '--json', '--budget', '3000', '--root', root, '--', query], root);
  if (!r.value) return void vscode.window.showErrorMessage(`KeepNeuro: ${r.error}`);
  const rows = hitRows(r.value);
  if (!rows.length) return void vscode.window.showInformationMessage(`KeepNeuro found nothing about "${query}".`);
  await choose(folder, query, rows.map((row) => ({ label: row.file + where(row), description: row.title, detail: row.text, row })));
}

const where = (row) => (row.page ? ` page ${row.page}` : row.line ? `:${row.line}` : '');

// explain asks about the selection or the word at the cursor.
async function explain() {
  const editor = vscode.window.activeTextEditor;
  const folder = await needProject(editor && editor.document.uri);
  if (!folder) return;
  const name = wordAt(editor) || (await vscode.window.showInputBox({ title: 'What refers to this', prompt: 'A file, function, note or part number' }));
  if (name && name.trim()) await showExplain(folder, name.trim());
}

function wordAt(editor) {
  if (!editor) return '';
  const { document, selection } = editor;
  const range = selection.isEmpty ? document.getWordRangeAtPosition(selection.active, /[\p{L}\p{N}_][\p{L}\p{N}_-]*/u) : selection;
  const text = range ? document.getText(range).trim() : '';
  return text.includes('\n') ? '' : text;
}

async function explainFile(uri) {
  const editor = vscode.window.activeTextEditor;
  const file = uri || (editor && editor.document.uri);
  const folder = file && (await needProject(file));
  if (!folder) return;
  if (vscode.workspace.getWorkspaceFolder(file) !== folder) return void vscode.window.showInformationMessage('KeepNeuro is not set up for the folder of this file.');
  await showExplain(folder, relative(folder.uri.fsPath, file.fsPath));
}

async function showExplain(folder, name) {
  const root = folder.uri.fsPath;
  const r = await run(kn, ['map', '--limit', '50', '--root', root, '--', 'explain', name], root);
  if (!r.ok) {
    // A word that is not a name in the map can still occur in the text.
    if (/nothing in this project is called/.test(r.error)) return find(folder, name);
    const text = /^unknown command/.test(r.error) ? `this needs a newer kn than ${version}. Install the current version.` : r.error;
    return void vscode.window.showErrorMessage(`KeepNeuro: ${text}`);
  }
  const rows = explainRows(r.out, (p) => fs.existsSync(path.join(root, p)));
  if (!rows.length) return void vscode.window.showInformationMessage(`KeepNeuro: nothing in the project refers to ${name}.`);
  const items = [];
  let section = '';
  for (const row of rows) {
    if (row.section !== section) items.push({ label: (section = row.section), kind: vscode.QuickPickItemKind.Separator });
    items.push({ label: row.label, row });
  }
  await choose(folder, name, items);
}

async function choose(folder, title, items) {
  const picked = await vscode.window.showQuickPick(items, { title, matchOnDescription: true, matchOnDetail: true });
  if (!picked || !picked.row) return;
  const { file, line } = picked.row;
  if (!file) return picked.row.label.startsWith('... ') ? undefined : showExplain(folder, picked.row.label.replace(/ L\d.*$| p\d.*$/, ''));
  const at = Math.max(0, line - 1);
  // vscode.open also takes files that are not text, such as a PDF.
  await vscode.commands.executeCommand('vscode.open', vscode.Uri.file(path.join(folder.uri.fsPath, file)), line ? { selection: new vscode.Range(at, 0, at, 0) } : {});
}

const relative = (root, file) => path.relative(root, file).split(path.sep).join('/');

// changed collects what was saved for one short sync. New, deleted and renamed
// entries can be folders, so after those kn looks for the changes itself.
function changed(uris, saved) {
  for (const uri of uris) {
    const folder = uri.scheme === 'file' && vscode.workspace.getWorkspaceFolder(uri);
    if (!folder || !ready.get(folder.uri.fsPath)) continue;
    const root = folder.uri.fsPath;
    const p = pending.get(root) || { paths: new Set(), all: false };
    if (saved) p.paths.add(relative(root, uri.fsPath));
    else p.all = true;
    clearTimeout(p.timer);
    p.timer = setTimeout(() => {
      pending.delete(root);
      sync(root, p.all ? [] : [...p.paths]);
    }, SYNC_DELAY_MS);
    pending.set(root, p);
  }
}

// sync refreshes the index. Without paths kn looks for changed files itself.
function sync(root, paths) {
  const some = paths.length > 0 && paths.length <= MOST_PATHS && !paths.some((p) => p.includes(','));
  return run(kn, ['sync', '--bg', '--root', root, ...(some ? ['--paths', paths.join(',')] : [])], root);
}

// mcpServers gives Copilot the search tool of every project that is set up. A
// project whose .vscode/mcp.json already names KeepNeuro is left out, because
// the same tool would be listed twice.
function mcpServers() {
  const list = folders().filter((f) => ready.get(f.uri.fsPath) && !hasOwnEntry(f.uri.fsPath));
  return list.map((f) => {
    const label = list.length > 1 ? `KeepNeuro (${f.name})` : 'KeepNeuro';
    const server = new vscode.McpStdioServerDefinition(label, kn, ['mcp', '--root', f.uri.fsPath], {}, version);
    server.cwd = f.uri;
    return server;
  });
}

function hasOwnEntry(root) {
  try {
    return /"keepneuro"\s*:/.test(fs.readFileSync(path.join(root, '.vscode', 'mcp.json'), 'utf8'));
  } catch {
    return false;
  }
}

module.exports = { activate };
