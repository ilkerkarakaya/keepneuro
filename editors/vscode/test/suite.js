'use strict';
const assert = require('assert');
const { spawn } = require('child_process');
const fs = require('fs');
const path = require('path');
const vscode = require('vscode');

const root = vscode.workspace.workspaceFolders[0].uri.fsPath;
const seen = { info: [], error: [], pick: [], title: [] };
let answer = {}; // what the person would type or choose next

vscode.window.showInformationMessage = async (text, ...buttons) => {
  seen.info.push(text);
  return buttons.find((b) => b === answer.button);
};
vscode.tasks.executeTask = async (task) => void (seen.task = task);
vscode.window.showErrorMessage = async (text) => void seen.error.push(text);
vscode.window.showWarningMessage = async (text) => void seen.info.push(text);
vscode.window.showInputBox = async () => answer.input;
vscode.window.showQuickPick = async (items, options) => {
  seen.pick = items;
  seen.title.push(options.title);
  return answer.pick && items.find(answer.pick);
};

const command = (name, ...args) => vscode.commands.executeCommand(`keepneuro.${name}`, ...args);
const file = (...p) => vscode.Uri.file(path.join(root, ...p));
const last = (list) => list[list.length - 1];

async function until(what, check) {
  for (const end = Date.now() + 15000; Date.now() < end; ) {
    if (await check()) return;
    await new Promise((r) => setTimeout(r, 200));
  }
  throw new Error(`timed out: ${what}`);
}

async function find(query) {
  answer = { input: query };
  seen.pick = [];
  await command('search');
  return seen.pick;
}

let api;
const tests = {
  async 'nothing is written before the setup'() {
    api = await vscode.extensions.getExtension('ilkerkarakaya.keepneuro').activate();
    assert.ok(!fs.existsSync(path.join(root, '.brain')));
    assert.deepEqual(api.mcpServers(), []);
    await command('search');
    assert.equal(last(seen.info), 'KeepNeuro is not set up for this project.');
    assert.ok(!fs.existsSync(path.join(root, '.brain')));
  },
  async 'setup reads the project and touches no editor settings'() {
    answer = { pick: (i) => i.label.startsWith('Share') };
    await command('setUp');
    assert.deepEqual(seen.error, []);
    assert.match(last(seen.info), /^KeepNeuro is ready\. It read \d+ files\.$/);
    assert.ok(fs.existsSync(path.join(root, '.brain')));
    for (const p of ['.vscode', '.claude', '.codex', '.mcp.json', 'AGENTS.md']) assert.ok(!fs.existsSync(path.join(root, p)), p);
  },
  async 'search opens the file at the line'() {
    answer = { input: 'pump limit', pick: (i) => i.row.file === 'docs/pump.md' };
    await command('search');
    assert.ok(seen.pick.length > 0);
    const editor = vscode.window.activeTextEditor;
    assert.equal(editor.document.uri.fsPath, file('docs', 'pump.md').fsPath);
    assert.equal(editor.selection.active.line, seen.pick.find(answer.pick).row.line - 1);
  },
  async 'a query cannot become an option'() {
    seen.error = [];
    await find('--root /');
    await find('-pump limit');
    assert.deepEqual(seen.error, []);
  },
  async 'the word at the cursor is explained'() {
    const doc = await vscode.workspace.openTextDocument(file('docs', 'pump.md'));
    const editor = await vscode.window.showTextDocument(doc);
    const at = doc.positionAt(doc.getText().indexOf('ZX4410') + 2);
    editor.selection = new vscode.Selection(at, at);
    answer = { pick: (i) => i.row && i.row.file === 'docs/test.md' };
    await command('explain');
    assert.equal(last(seen.title), 'ZX4410');
    assert.equal(vscode.window.activeTextEditor.document.uri.fsPath, file('docs', 'test.md').fsPath);
    assert.equal(vscode.window.activeTextEditor.selection.active.line, 2);
  },
  async 'a word without a place in the map is searched'() {
    const doc = await vscode.workspace.openTextDocument(file('docs', 'pump.md'));
    const editor = await vscode.window.showTextDocument(doc);
    const at = doc.getText().indexOf('pump limit');
    editor.selection = new vscode.Selection(doc.positionAt(at), doc.positionAt(at + 10));
    answer = {};
    await command('explain');
    assert.equal(last(seen.title), 'pump limit');
    assert.ok(seen.pick.some((i) => i.row.file === 'docs/pump.md'));
  },
  async 'a file from the explorer is explained'() {
    answer = {};
    await command('explainFile', file('docs', 'pump.md'));
    assert.equal(last(seen.title), 'docs/pump.md');
    assert.ok(seen.pick.some((i) => i.row && i.row.label.startsWith('ZX4410')));
  },
  async 'a saved change is found without another step'() {
    const doc = await vscode.workspace.openTextDocument(file('docs', 'test.md'));
    const edit = new vscode.WorkspaceEdit();
    edit.insert(doc.uri, new vscode.Position(2, 0), 'The gasket hardness is 70 Shore.\n');
    await vscode.workspace.applyEdit(edit);
    await doc.save();
    await until('saved change', async () => (await find('gasket hardness')).some((i) => i.row.file === 'docs/test.md'));
  },
  async 'a renamed folder is followed'() {
    const edit = new vscode.WorkspaceEdit();
    edit.renameFile(file('docs'), file('papers'));
    assert.ok(await vscode.workspace.applyEdit(edit));
    await until('renamed folder', async () => (await find('gasket hardness')).some((i) => i.row.file === 'papers/test.md'));
    assert.ok(!seen.pick.some((i) => i.row.file.startsWith('docs/')));
  },
  async 'a new release is offered once'() {
    const messages = seen.info.length;
    answer = { button: 'Update' };
    await api.offerRelease('99.1.0');
    assert.match(last(seen.info), /^kn 99\.1\.0 is available/);
    assert.deepEqual(seen.task.execution.args, ['update', '--yes']);
    answer = {};
    await api.offerRelease('99.1.0');
    assert.equal(seen.info.length, messages + 1);
    await api.offerRelease('99.2.0');
    assert.equal(seen.info.length, messages + 2);
  },
  async 'the MCP server answers'() {
    const [server] = api.mcpServers();
    assert.equal(server.label, 'KeepNeuro');
    assert.match(server.version, /^\d+\.\d+\.\d+/);
    const text = await callRecall(server, 'gasket hardness');
    assert.match(text, /papers\/test\.md/);
    assert.match(text, /70 Shore/);
  },
  async 'the server is not offered twice'() {
    fs.mkdirSync(path.join(root, '.vscode'));
    fs.writeFileSync(path.join(root, '.vscode', 'mcp.json'), '{"servers": {"keepneuro": {"command": "kn"}}}');
    assert.deepEqual(api.mcpServers(), []);
  },
  async 'a wrong program path is reported'() {
    const settings = vscode.workspace.getConfiguration('keepneuro');
    const before = settings.get('path');
    await settings.update('path', path.join(root, 'missing'), vscode.ConfigurationTarget.Global);
    await until('settings change', () => api.mcpServers().length === 0);
    await command('search');
    assert.match(last(seen.info), /there is no program at/);
    await settings.update('path', before, vscode.ConfigurationTarget.Global);
  },
};

// callRecall starts the server the way VS Code does and asks for one search.
function callRecall(server, query) {
  return new Promise((resolve, reject) => {
    const p = spawn(server.command, server.args, { cwd: server.cwd.fsPath, env: { ...process.env, ...server.env } });
    const timer = setTimeout(() => (p.kill(), reject(new Error('the server gave no answer'))), 15000);
    const send = (m) => p.stdin.write(JSON.stringify({ jsonrpc: '2.0', ...m }) + '\n');
    let buffer = '';
    p.on('error', reject);
    p.stdout.on('data', (d) => {
      buffer += d;
      for (let i; (i = buffer.indexOf('\n')) >= 0; buffer = buffer.slice(i + 1)) {
        const m = JSON.parse(buffer.slice(0, i));
        if (m.id === 1) {
          send({ method: 'notifications/initialized' });
          send({ id: 2, method: 'tools/call', params: { name: 'kn_recall', arguments: { query } } });
        } else if (m.id === 2) {
          clearTimeout(timer);
          p.kill();
          resolve(JSON.stringify(m.result));
        }
      }
    });
    send({ id: 1, method: 'initialize', params: { protocolVersion: '2025-06-18', capabilities: {}, clientInfo: { name: 'test', version: '1' } } });
  });
}

exports.run = async () => {
  const lines = [`VS Code ${vscode.version}`];
  let failed = 0;
  for (const [name, fn] of Object.entries(tests)) {
    try {
      await fn();
      lines.push(`ok   ${name}`);
    } catch (e) {
      failed++;
      lines.push(`FAIL ${name}\n${e.stack}\nmessages: ${JSON.stringify(seen.info)} ${JSON.stringify(seen.error)}`);
    }
  }
  lines.push(failed ? `${failed} failed` : 'all passed', '');
  fs.writeFileSync(process.env.KN_TEST_RESULT, lines.join('\n'));
  if (failed) throw new Error(`${failed} failed`);
};
