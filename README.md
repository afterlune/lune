<p align="center">
  <picture>
    <source media="(max-width: 600px) and (prefers-color-scheme: dark)" srcset="docs/images/hero-mobile-dark.webp">
    <source media="(max-width: 600px)" srcset="docs/images/hero-mobile-light.webp">
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/hero-dark.webp">
    <img src="docs/images/hero-light.webp" width="100%" alt="Lune — From intent to execution. Run tools, verify results and pick up where you left off.">
  </picture>
</p>

<p align="center">
  An AI harness for your terminal, browser and desktop.
</p>

<p align="center">
  <a href="https://github.com/afterlune/lune/releases/latest"><img src="docs/images/download.svg" alt="Download Lune"></a>&nbsp;&nbsp;
  <a href="#quickstart"><img src="docs/images/quickstart.svg" alt="Quickstart"></a>
</p>

<p align="center">
  <sub>Linux &nbsp; · &nbsp; macOS &nbsp; · &nbsp; Windows x64 &nbsp; · &nbsp; <a href="#go-sdk">Go SDK</a></sub>
</p>

<a id="install"></a>

## Quickstart

**1. Install** · Linux & macOS

```sh
curl -fsSL https://raw.githubusercontent.com/afterlune/lune/main/scripts/install.sh | sh
```

<details>
<summary>Windows x64 · PowerShell 5.1 or later</summary>

```powershell
& ([scriptblock]::Create((Invoke-WebRequest -UseBasicParsing 'https://raw.githubusercontent.com/afterlune/lune/main/scripts/install-release.ps1').Content))
```

</details>

<details>
<summary>Manual installation and upgrades</summary>

Choose your [release archive](https://github.com/afterlune/lune/releases/latest), verify it against `SHA256SUMS` and put `lune`, `lune-sandbox` and `engram` together in a directory on your `PATH`.

The installer preserves an existing `~/.lune/config.json`. If you have an older data layout, [back up your data before upgrading](scripts/UPGRADE.txt).

</details>

**2. Start Lune** · Open a new terminal in your project folder.

```sh
lune
```

Connect ChatGPT or OpenRouter, or [configure another provider](config.example.json).

**3. Ask about your project**

```text
Where is the entry point?
How do I run the tests?
```

<br>

<h3 align="center">One order. One failing test.</h3>
<p align="center">Shipping should be free at $50. The store only waives the fee above $50.</p>

<p align="center">
  <a href="docs/images/lune-tui.png">
    <picture>
      <source media="(max-width: 600px)" srcset="docs/images/lune-mobile.png">
      <source media="(prefers-reduced-motion: reduce)" srcset="docs/images/lune-tui.png">
      <img src="docs/images/lune-tui.gif" width="960" alt="Lune reproduces a failing shipping test, changes the $50 threshold to include equality and reruns all three tests successfully.">
    </picture>
  </a>
</p>

<h3 align="center">From terminal to browser</h3>
<p align="center">Run <code>lune web</code> in the same project to see the fix alongside the conversation.</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/workspace-dark.webp">
    <img src="docs/images/lune-web.png" width="100%" alt="Storefront in Lune Web. The file preview shows the corrected shipping condition next to the test results.">
  </picture>
</p>

<h3 align="center">Approvals can wait</h3>
<p align="center">Close the terminal and return with <code>lune resume</code>. The command waits for your decision.</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/approval-dark.webp">
    <img src="docs/images/approval-light.webp" width="100%" alt="A paused command awaits a decision. Deny it, allow it once or allow the same action for this session.">
  </picture>
</p>

> [!IMPORTANT]
> **Read-only mode can still expose secrets to the model.** Isolate untrusted tasks in a separate account or container with only the files they need.

<details>
<summary>Configuration</summary>

On Linux and macOS, edit `~/.lune/config.json`. On Windows, use `%USERPROFILE%\.lune\config.json`.

When a shared model catalog is configured, the local terminal uses it with workspace overrides. Editing the file alone won't replace a saved credential. Run `lune --model-source` to see which settings apply.

</details>

<details>
<summary>Resume a session</summary>

In the TUI, type `/resume`. Use <kbd>←</kbd> <kbd>→</kbd> to switch between this project and all workspaces. Search by title, path or ID and press <kbd>Enter</kbd> to return to the original workspace with its saved permissions.

Use `lune resume --all` to start with all workspaces. In the line CLI, use `/resume --all` followed by `/resume --all <id-or-prefix>`.

</details>

<a id="go-sdk"></a>
<details>
<summary>Go SDK · Embed Lune in your application</summary>

Bring your own model. The execution loop and checkpoints use only the Go standard library (Go 1.27.5 or later).

```sh
go get github.com/afterlune/lune
```

```go
func ask(ctx context.Context, model lune.Model, prompt string) (string, error) {
    session, err := lune.NewSession(lune.Config{Model: model})
    if err != nil {
        return "", err
    }
    defer session.Close()
    result, err := session.Run(ctx, prompt)
    return result.Answer, err
}
```

[Go reference](https://pkg.go.dev/github.com/afterlune/lune) · [Add tools and SQLite from the app module](scripts/testdata/consumer.go)

</details>

---

<p align="center">
  <b>LUNE</b> &nbsp; / &nbsp;
  <a href="ROADMAP.md">Roadmap</a> &nbsp; · &nbsp;
  <a href="app/internal/host/docs/runtime-protocol-v1.md">Runtime protocol</a> &nbsp; · &nbsp;
  <a href="AGENTS.md">Contributing</a> &nbsp; · &nbsp;
  <a href="LICENSE">Apache 2.0</a>
</p>
