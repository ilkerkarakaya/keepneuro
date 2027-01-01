// The parts of the extension that do not need VS Code.
'use strict';

const { execFile } = require('child_process');
const fs = require('fs');
const os = require('os');
const path = require('path');

function isFile(p) {
  try {
    return fs.statSync(p).isFile();
  } catch {
    return false;
  }
}

// findKn returns the full path of the kn program, or '' when there is none.
// A path from the settings is used as it is: if it is wrong, no other program
// is taken in its place. Relative PATH entries are skipped, so that a project
// cannot supply the program.
function findKn(configured, env = process.env, platform = process.platform, home = os.homedir()) {
  if (configured) return path.isAbsolute(configured) && isFile(configured) ? configured : '';
  const win = platform === 'win32';
  const name = win ? 'kn.exe' : 'kn';
  const key = Object.keys(env).find((k) => (win ? k.toUpperCase() : k) === 'PATH');
  const dirs = (key ? env[key] : '').split(win ? ';' : ':').map((d) => d.replace(/^"(.*)"$/, '$1'));
  if (win) dirs.push(path.join(env.LOCALAPPDATA || path.join(home, 'AppData', 'Local'), 'keepneuro', 'bin'));
  else dirs.push(path.join(home, '.local', 'bin'));
  for (const d of dirs) {
    if (path.isAbsolute(d) && isFile(path.join(d, name))) return path.join(d, name);
  }
  return '';
}

// run starts kn without a shell and never rejects.
function run(kn, args, cwd, timeout = 120000) {
  return new Promise((resolve) => {
    execFile(kn, args, { cwd, timeout, windowsHide: true, maxBuffer: 32 << 20 }, (err, stdout, stderr) => {
      resolve({ ok: !err, out: String(stdout), error: err ? reason(String(stderr)) || err.message : '' });
    });
  });
}

// reason picks the line of stderr that says what went wrong. kn can also print
// a notice there about assistants that still use an older version.
function reason(stderr) {
  const lines = stderr.split(/\r?\n/).map((l) => l.trim()).filter(Boolean);
  return lines.find((l) => !/^(kn is now |Run 'kn update')/.test(l)) || '';
}

// hitRows turns the JSON answer of "kn recall" into rows to choose from.
function hitRows(json) {
  return (json.hits || []).map((h) => ({
    file: h.path,
    line: h.line_start || 0,
    page: h.page || 0,
    title: h.heading || h.title || '',
    text: firstText(h.snippet || ''),
  }));
}

// firstText is the snippet on one line, without line numbers and headings.
function firstText(snippet) {
  const lines = snippet.split('\n').map((l) => l.replace(/^L\d+: ?/, '').trim());
  const body = lines.filter((l) => l && !/^(#|\|?[\s|:-]+$)/.test(l));
  return (body.length ? body : lines.filter(Boolean)).join(' ').slice(0, 300);
}

// explainRows turns the text of "kn map explain" into rows. exists says
// whether a project path is a file; it separates a path from what follows it.
function explainRows(text, exists) {
  const rows = [];
  let section = '';
  for (const line of text.split(/\r?\n/)) {
    if (line.startsWith('- ')) {
      const label = line.slice(2);
      if (label.startsWith('... ')) rows.push({ section, label, file: '', line: 0, page: 0 });
      else rows.push({ section, label, ...place(label, exists) });
      continue;
    }
    const declared = /^.+ \(code\), declared in (.+)$/.exec(line);
    if (declared) {
      for (const f of declared[1].split(', ')) rows.push({ section: 'Declared in', label: f, ...place(f, exists) });
    } else if (line.endsWith(':')) section = line.slice(0, -1).replace(/ \(quoted source text.*$/, '');
  }
  return rows;
}

function place(label, exists) {
  const ends = [label.length];
  for (const m of label.matchAll(/ L\d| p\d+\b| "| \[|: /g)) ends.push(m.index);
  const end = ends.sort((a, b) => b - a).find((e) => exists(label.slice(0, e)));
  if (end === undefined) return { file: '', line: 0, page: 0 };
  const at = /^ (?:L(\d+)|p(\d+))/.exec(label.slice(end)) || [];
  return { file: label.slice(0, end), line: Number(at[1] || 0), page: Number(at[2] || 0) };
}

module.exports = { findKn, run, reason, hitRows, explainRows };
