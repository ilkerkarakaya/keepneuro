# KeepNeuro for VS Code

Search your project's documents, notes and code, and open the answer at the right line. Copilot gets the same search as a tool.

The extension runs the [`kn`](https://github.com/ilkerkarakaya/keepneuro) program on your computer. The extension makes no network calls and collects no usage data. `kn` asks GitHub at most once a day whether a newer version exists, and the extension then offers the update. When Copilot uses the search tool, the passages it finds become part of your Copilot chat.

## Start

1. [Install `kn`](https://github.com/ilkerkarakaya/keepneuro#1-install).
2. Open your project and run **KeepNeuro: Set Up This Project** from the Command Palette. This creates a `.brain` folder and reads the project once. You choose whether the folder shows up in Git.

## What it does

| Command | Result |
| --- | --- |
| **Search Project** | Finds passages in Markdown, PDF, Word, text and code files. Choose one to open the file at that line. For a PDF the list shows the page. |
| **What Refers to This** | Right-click a word in the editor: a function, a part number, a note. Shows where it is declared, used or mentioned. A word that is not in the map is searched instead. |
| **What Refers to This File** | Right-click a file in the Explorer. Shows what uses, cites or links to it. |

Saved, renamed and deleted files are picked up after about a second.

**Copilot:** the `kn_recall` tool of each project that is set up appears in Copilot's tool list. VS Code can ask you to trust the server the first time. If `.vscode/mcp.json` already names KeepNeuro, that entry is used and the tool is not added again.

## Limits

- The two "What Refers to This" commands need `kn` 2.8.0 or newer.
- The extension does not work in Restricted Mode or in folders that are not on a disk, because it runs a program on the project's files.
- A project that you cloned with a `.brain` folder is used only after you set it up on your computer.
- Changes made outside VS Code are picked up when the window opens again, or with `kn sync` in a terminal.

## Setting

`keepneuro.path`: the full path of `kn`, if it is not on `PATH` or in the usual install folder. A project cannot change this setting.

## Remove

Run `kn deinit` in a terminal to see what the setup added to a project, and `kn deinit --apply` to take it back. Then uninstall the extension.
