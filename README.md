# CPA Combo Access

A native plugin for CLIProxyAPI v8 (built against the v8.1.8 SDK, tested with native v8.1.13). It adds two tabs to Management Center:

- **Combos:** Create a client-facing model name, choose model/provider pairs from a searchable dropdown, and drag the numbered rows by their handles to set fallback order. The first row runs first. Drag the handles in the sidebar, or select a combo and use **Move up** or **Move down**, to save the display order separately. This does not change model fallback order or key access. Search text is never saved as a model. The same model from two providers can be two separate steps. Older entries marked **Auto provider** keep using CPA’s provider selection.
- **Key Access:** Select an existing CPA key. Choose allowed combos and allowed direct models separately. Model grants apply to the model ID across its listed providers. Optionally set one shared token allowance for that key.

A key can call `standard-cost-daily-work` without being able to call its backing model directly. A saved empty list grants nothing in that list. A key with no saved rules keeps its existing direct-model access and cannot call combos managed by this plugin. `/v1/models` reflects these rules.

**Nested combos:** Pick another enabled combo from the same picker. Its models run in order before the parent moves to the next entry. An exact model/provider pair is tried at most once. Parent grants do not grant direct access to children or models. Disabled children are skipped; remove references before deleting a child. Renames preserve references. Loops are rejected, and each combo is limited to eight levels and 100 distinct model attempts.

**Edit permissions:** Key Access shows the selected combos and direct models, not the full catalog. Select **Choose** beside either list to search or select all. With a search active, the bulk control affects only matching rows. **Cancel** discards changes in the dialog. **Done** updates the draft; **Save access** applies it. Future models and combos are not automatically granted.

## Token limits

In **Key Access**, choose a key, change **Token limit** from **Unlimited**, enter the amount in **millions of tokens**, then select **Save access**. For example, `0.1` means 100,000 tokens and `100` means 100,000,000. The input shows the exact total as you type. You can use up to six decimal places (`0.000001` = one token). Usage and remaining amounts are abbreviated (K, M, B) for display only; saved limits, API values, and accounting use whole tokens.

Daily resets at 00:00 UTC, weekly on Monday at 00:00 UTC, monthly on the first at 00:00 UTC. **Never reset** has no scheduled reset. The API key picker shows each masked key’s saved status: **Unlimited**, used / allowed (for example, **32.5M / 100M**), or **Limit reached**. The picker and meter refresh together every 15 seconds while Key Access is visible. Switching keys or editing a draft does not change the saved limit. If totals cannot be read, the picker shows **Usage unavailable**, not zero.

- The limit is separate from access rules. A limit alone leaves default access unchanged. Selecting a grant enables restrictions; to explicitly deny everything, enable restrictions and select nothing. **Remove saved rules** leaves the token limit intact.
- Each upstream generation counts once, including reported tokens from a failed or empty attempt before fallback. The alias itself is not charged. The counter uses CPA’s reported total, not estimates or Headroom savings. Cache and reasoning subsets are not added twice. Calls without reported totals cannot be charged. The dashboard flags missing totals on successful calls and some interrupted streams.
- A denied model still returns 403. Once recorded usage reaches the limit, new permitted requests get 429 before fallback or dispatch. The error gives the next reset when scheduled. **This is not a hard ceiling:** usage arrives asynchronously, and running or simultaneous requests can finish over the limit.
- Usage belongs to the UTC day the provider call started. Changing the amount or period reuses recorded days in the selected window. Unlimited stops counting without erasing previous totals. **Reset usage** clears all recorded days for that key after confirmation and ignores late reports for calls started before the reset.
- On first opt-in the plugin creates `settings.json.usage.sqlite` beside the configured settings file. Keep both together; back up SQLite consistently, including pending WAL changes. It stores hashed scopes, daily totals, missing counts, reset times, and short-lived hashed execution IDs, not prompts, answers, raw keys, or error bodies. If the ledger is unavailable on startup, limited keys return 503 rather than receiving fresh credit. Unlimited keys continue normally.

## Install

Use **Management Center → Plugin Store → CPA Combo Access → Install**. The plugin is listed in the [official store](https://github.com/router-for-me/CLIProxyAPI-Plugins-Store/pull/420). For a manual install, download the archive for your platform from [GitHub Releases](https://github.com/kazimshah39/cpa-plugin-combo-access/releases/latest) and verify its SHA-256 against `checksums.txt`. Packages are provided for Linux, macOS, and Windows on amd64 and arm64. Use the plugin-enabled CLIProxyAPI build, not a `no-plugin` build.

Extract the library into CPA's `plugins/<goos>/<goarch>/` folder (for example, `plugins/linux/amd64/`), and enable the plugin with the configuration below. Store installs configure the plugin automatically. On Linux, the release library requires glibc 2.28 or newer.

**Combo names:** Use 1–80 characters, starting with a letter or digit. Uppercase and lowercase English letters, digits, hyphens, underscores, and dots are allowed (for example, `Opus` or `Opus_Fallback.v2`). Use the exact saved spelling in API requests. Names cannot clash with another combo, a registered model, a reserved alias, or `auto`, even if the case differs. If a CPA model alias already uses the name, the editor identifies the provider. Choose a different name, or rename the provider’s alias in Management Center first if you no longer need it. Combo Access cannot take over an existing alias.

## Build from source

Requires Go 1.26.10, Python 3.12, and a C compiler for the target. The project does not use local reference clones. For Intel macOS, first run `bash scripts/prepare-darwin-amd64-go.sh /path/to/new/go-plugin` and put that toolchain's `bin` first on `PATH` when building the plugin. Do not use it to build the CPA host. The following commands build and test on Linux amd64:

```sh
bash scripts/package.sh
(cd dist && sha256sum -c checksums.txt)
CPA_TEST_HOST="$HOME/cliproxyapi/cli-proxy-api" \
  CPA_TEST_ARTIFACT="$PWD/dist/cpa-combo-access-v0.2.4.so" python3 scripts/integration.py
```

For Docker, keep the plugin and its settings in the mounted plugin directory. Do not hand-edit settings while CPA is running. If you change CPA's plugin directory, set `state_file` to a writable path in that mounted directory. Back it up before an update. Before downgrading below v0.1.8, rename any combos containing uppercase letters, underscores, or dots, or restore compatible settings from backup. Versions below v0.1.7 also require removing nested combo entries.

```yaml
plugins:
  enabled: true
  configs:
    cpa-combo-access:
      enabled: true
      priority: 20  # Run before Headroom at priority 10, if installed.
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

Version 0.2.4 retains the existing checks for `POST /v1/chat/completions`, `POST /v1/responses` (with and without streaming), and OpenAI `GET /v1/models`. Separate native v8.1.13 probes checked direct Claude Messages accounting and Responses WebSocket admission, not full protocol coverage. Do not rely on the plugin to protect unverified endpoints such as Codex Live.

**Disabled or deleted providers:** Saved entries stay in place, but combos skip model/provider pairs that are no longer registered with CPA. The picker only offers registered pairs. Click **Reload** in Combo Access after a provider change to refresh the **Skipped** labels. If the same pair becomes available again, it resumes at its saved position. A pinned entry never switches providers; an **Auto provider** entry remains eligible if another provider lists the model. If every entry is unavailable, requests return 503 and the alias is omitted from `/v1/models` until a candidate returns. This is a registration check, not a health probe; temporary upstream problems still use normal fallback. If CPA’s registration lookup fails, normal routing continues with the saved provider pins.

The plugin advances through the available models in order on 402 (upstream payment or credits required), 429, 500, 502, 503, or 504. Explicit payment or credit errors in an opening stream also allow fallback. A model callback's HTTP 403 is treated as a billing failure only if the original upstream JSON contains a recognized quota or balance code and no conflicting error type. Plain 403s stay terminal; the `insufficient_quota` label CPA can add to the client response does not count. If the last candidate has a billing failure, the client gets HTTP 402 and a billing explanation without upstream account details. CPA may still retry a candidate's credentials. Invalid requests and safety blocks do not trigger a switch.

For streams, the plugin briefly holds opening events such as an assistant role or `response.created`. If the stream fails or completes without output, it can try the next model. When there is another candidate, a model gets up to 15 seconds to start producing output. Claude can think for longer than that while sending only reasoning events with hidden (empty) text. In Chat Completions these events show that the model is working, so each one restarts the 15-second limit. If the model is still thinking after 15 seconds, the plugin passes the stream through and stays with that model. A silent model still falls back. The first candidate can get one extra try after 250 ms on a quick upstream 502 or 503, but only when at least 10 seconds remain in the original window. It does not get another try for billing, rate limits, empty streams, or a startup timeout. Text, reasoning, tool calls, and output inside a completed Responses event all count as output. When the opening is too large to inspect safely, the plugin passes the original stream through and no longer tries another model. After forwarding output, the plugin does not switch models: the client keeps the partial answer and receives an error if the stream fails.

CPA logs candidate retries and switches (`combo-access: candidate routing`) and one `combo-access: request summary` for each combo execution. The summary names the successful or final candidate, counts dispatches, and distinguishes a clean host stream end from a failure after output was committed. `first_output_ms` measures time from candidate dispatch to the first recognized useful output; it is absent when the plugin passes through an opening it cannot classify or inspect. Opening counts are capped. A candidate HTTP 403 at the model callback adds `upstream_status: 403` and `quota_403`: `confirmed_quota` (routed as 402), `unrecognized_code`, `no_usable_code`, or `conflicting_code`. The log never includes the upstream code, type, or body. A stream-read error can also add `stream_failure`: `provider_error`, `missing_completion`, `connection_dropped`, or `unknown`. These are diagnostic labels only. For example, CPA may report a broken transport as missing completion if it only passes the missing-terminal error to the plugin. The authenticated combo editor warns when CPA reports that every enabled credential for a backup provider needs sign-in. This is advisory, not an availability probe, and does not affect routing. A confirmed credential-selection 503 is logged as `no_usable_credentials`, distinct from an unclassified upstream 503. A startup timeout at `open` means CPA had not returned a usable stream; `await_output` means Combo Access was still waiting for useful output after opening it. Neither a clean host stream end nor HTTP 200 is independent proof of client delivery.

On each host-owned candidate stream close, Combo Access can send an optional outcome with that stream's ID: `forwarded` after a clean close with nonempty data forwarded, including tool calls; `empty_stream` for a confirmed empty response; `failed_before_output` for a known stream failure; or `interrupted` for an error after forwarding began. Uncertain, cancelled, and abandoned streams have no outcome field. These observations are not delivery receipts and contain no account or caller identity. Older hosts may ignore the extra field. They do not change fallback or stream cleanup.

On native CPA, join these lines to Quota First Router's `codex pick` and `codex usage` logs using the short CPA request ID (the last eight characters of `trace_id`). Match pick and usage by `selection_id`, not account alone. A pick without usage is not proof of execution. CPA's usage-based `cpa_ttft_ms` and the combo's `first_output_ms` measure different points in the request. No prompts, output, credentials, or raw upstream errors are logged by these diagnostics. Money billing, smart routing, and key management are not included. Other plugins' rules still apply.

## License

[MIT](LICENSE). See [third-party notices](THIRD_PARTY_NOTICES.md); release archives also include dependency licenses.
