// Runs test/suite.js inside VS Code, with its own profile, project and
// KeepNeuro state, so that nothing of the user's setup is read or changed.
//   VSCODE_BIN  the VS Code program (Code.exe, code)
//   KN_BIN      the kn program to test with
'use strict';
const { spawnSync } = require('child_process');
const fs = require('fs');
const os = require('os');
const path = require('path');

const { VSCODE_BIN, KN_BIN } = process.env;
if (!VSCODE_BIN || !KN_BIN) {
  console.error('Set VSCODE_BIN and KN_BIN to the full paths of VS Code and kn.');
  process.exit(2);
}
const dir = fs.realpathSync.native(fs.mkdtempSync(path.join(os.tmpdir(), 'kn-vscode-')));
const project = path.join(dir, 'my project');
fs.mkdirSync(path.join(project, 'docs'), { recursive: true });
fs.writeFileSync(path.join(project, 'docs', 'pump.md'), '# ZX4410 pump\n\nThe ZX4410 pump limit is 12 bar.\n');
fs.writeFileSync(path.join(project, 'docs', 'test.md'), '# Test report\n\nWe tested the ZX4410 for two days.\n');
const user = path.join(dir, 'profile', 'User');
fs.mkdirSync(user, { recursive: true });
fs.writeFileSync(path.join(user, 'settings.json'), JSON.stringify({ 'keepneuro.path': KN_BIN, 'telemetry.telemetryLevel': 'off', 'update.mode': 'none', 'extensions.autoUpdate': false }));

const result = path.join(dir, 'result.txt');
const env = { ...process.env, LOCALAPPDATA: dir, XDG_STATE_HOME: dir, KEEPNEURO_STATE_DIR: path.join(dir, 'state'), KN_TEST_RESULT: result };
delete env.ELECTRON_RUN_AS_NODE;
const run = spawnSync(
  VSCODE_BIN,
  [
    project,
    '--new-window',
    '--disable-extensions',
    '--disable-workspace-trust',
    '--skip-welcome',
    '--skip-release-notes',
    `--user-data-dir=${path.join(dir, 'profile')}`,
    `--extensions-dir=${path.join(dir, 'extensions')}`,
    `--extensionDevelopmentPath=${process.env.EXTENSION_DIR || path.join(__dirname, '..')}`,
    `--extensionTestsPath=${path.join(process.env.EXTENSION_DIR || path.join(__dirname, '..'), 'test', 'suite.js')}`,
  ],
  { env, timeout: 120000 },
);
console.log(fs.existsSync(result) ? fs.readFileSync(result, 'utf8') : `no result: ${run.error || run.stderr}`);
const ok = run.status === 0 && fs.existsSync(result) && /\nall passed\n$/.test(fs.readFileSync(result, 'utf8'));
try {
  fs.rmSync(dir, { recursive: true, force: true, maxRetries: 10, retryDelay: 300 });
} catch (e) {
  console.log(`left behind: ${dir} (${e.code})`);
}
process.exit(ok ? 0 : 1);
