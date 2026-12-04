# CPA Combo Access

A native plugin for CLIProxyAPI v8.1.8. It adds two tabs to Management Center:

- **Combos:** Create a client-facing model name, choose model/provider pairs from a searchable dropdown, and drag the selected chips by their handles to set fallback order. Search text is never saved as a model. The same model from two providers can be two separate steps. Older entries marked **Auto provider** keep using CPA’s provider selection.
- **Key Access:** Select an existing CPA key. Choose allowed combos and allowed direct models separately. Model grants apply to the model ID across its listed providers.

A key can call `standard-cost-daily-work` without being able to call its backing model directly. A saved empty list grants nothing in that list. A key with no saved rules keeps its existing direct-model access and cannot call combos managed by this plugin. `/v1/models` reflects these rules.

**Nested combos:** Pick another enabled combo from the same picker. Its models run in order before the parent moves to the next entry. An exact model/provider pair is tried at most once. Parent grants do not grant direct access to children or models. Disabled children are skipped; remove references before deleting a child. Renames preserve references. Loops are rejected, and each combo is limited to eight levels and 100 distinct model attempts.

**Bulk grants:** Select all combos or all direct models on the Key Access tab. With a model search active, the bulk control affects only matching rows. Save access to apply the explicit selections; future models and combos are not automatically granted.

## Install

Use **Management Center → Plugin Store → CPA Combo Access → Install**. The plugin is listed in the [official store](https://github.com/router-for-me/CLIProxyAPI-Plugins-Store/pull/420). For a manual install, download the archive for your platform from [GitHub Releases](https://github.com/kazimshah39/cpa-plugin-combo-access/releases/latest) and verify its SHA-256 against `checksums.txt`. Packages are provided for Linux, macOS, and Windows on amd64 and arm64. Use the plugin-enabled CLIProxyAPI build, not a `no-plugin` build.

Extract the library into CPA's `plugins/<goos>/<goarch>/` folder (for example, `plugins/linux/amd64/`), and enable the plugin with the configuration below. Store installs configure the plugin automatically. On Linux, the release library requires glibc 2.28 or newer.

**Combo names:** Use 1–80 characters, starting with a letter or digit. Uppercase and lowercase English letters, digits, hyphens, underscores, and dots are allowed (for example, `Opus` or `Opus_Fallback.v2`). Use the exact saved spelling in API requests. Names cannot clash with another combo, a registered model, a reserved alias, or `auto`, even if the case differs.

## Build from source

Requires Go 1.26.10, Python 3.12, and a C compiler for the target. The project does not use local reference clones. For Intel macOS, first run `bash scripts/prepare-darwin-amd64-go.sh /path/to/new/go-plugin` and put that toolchain's `bin` first on `PATH` when building the plugin. Do not use it to build the CPA host. The following commands build and test on Linux amd64:

```sh
bash scripts/package.sh
(cd dist && sha256sum -c checksums.txt)
python3 scripts/integration.py
```

For Docker, keep the plugin and its settings in the mounted plugin directory. Do not hand-edit settings while CPA is running. If you change CPA's plugin directory, set `state_file` to a writable path in that mounted directory. Back it up before an update. Before downgrading below v0.1.8, rename any combos containing uppercase letters, underscores, or dots, or restore compatible settings from backup. Versions below v0.1.7 also require removing nested combo entries.

```yaml
plugins:
  enabled: true
  configs:
    cpa-combo-access:
      enabled: true
      state_file: plugins/cpa-combo-access/settings.json
      reserved_aliases: []
```

If running alongside another combo router, list its active aliases under `reserved_aliases` to prevent collisions. Remove a name from that list when it is no longer in use. Only combos created in this plugin appear in its Combos and Key Access tabs.

Open **Management Center → Plugins → Combo Access**, or `/v0/resource/plugins/cpa-combo-access/settings` on the CPA host. The plugin connects automatically if you signed in to Management Center on the same address with **Remember password** enabled. Otherwise, enter your management key in the plugin. The page derives key IDs locally and works over HTTP, but use HTTPS for remote access when possible so API keys and the management key are encrypted in transit. The page does not persist the management key or show full client keys. The Key Access dropdown shows names saved by Management Center in the same browser on the same CPA address. Unnamed keys are listed by number and a masked suffix; click Reload after renaming a key.

Combo Access follows your dashboard’s colors live in both Management Center and Oh My CPA, including custom Oh My CPA palettes. When opened on its own, it follows your browser’s light or dark setting.

**Oh My CPA:** Open **Combo Access** in the Oh My CPA sidebar. It uses your existing Oh My CPA login, so you do not need to enter the management key again. Key Access uses names saved in Oh My CPA. Click **Reload** after renaming a key there. The plugin uses Oh My CPA’s authenticated key list with `include_keys=true` to match names to exact keys. It renders only the name and masked suffix; names and raw keys are not written to plugin settings. If the lookup is unavailable, the plugin uses the normal CPA key list.

## Release verification

[Build and test](https://github.com/kazimshah39/cpa-plugin-combo-access/actions/workflows/ci.yml) runs the mock-upstream access matrix and Chromium dashboard tests in isolated Docker. [Release packages](https://github.com/kazimshah39/cpa-plugin-combo-access/actions/workflows/release.yml) runs the integration suite with the packaged library in a native CPA v8.1.8 process on each release platform, then checks all six archive layouts and SHA-256 checksums.

## Supported routes and behavior

Version 0.1.13 verifies `POST /v1/chat/completions`, `POST /v1/responses` (with and without streaming), and OpenAI `GET /v1/models`. Do not rely on the plugin to protect unverified CPA endpoints, such as WebSocket Responses, Codex Live, or other protocols.

Each configured model is tried at most once by the plugin, in order, on 429, 500, 502, 503, or 504. CPA may still retry a candidate's credentials. The plugin does not switch after sending output and does not switch after a client error like 400. Billing, quotas, smart routing, and key management are not included. Other plugins' rules still apply.

## License

[MIT](LICENSE). See [third-party notices](THIRD_PARTY_NOTICES.md); release archives also include dependency licenses.
