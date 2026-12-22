# cpa-plugin-auto-mode-review

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (CPA) plugin that answers the server-side safety review of Claude Code's auto mode.

Auto mode requests a review of each tool call through the `safeguards` request field and expects the verdicts in the response's `safeguard_results`. When CPA routes Claude Code to other models, nothing answers that request, and Claude Code denies every action that needs a review. This plugin reviews each response's tool calls with a reviewer model that CPA routes like any other request, and writes the verdicts where Claude Code expects them.

## Building

Requires: Go 1.26.10 or newer and a C compiler.

```sh
make
```

This writes `auto-mode-review.so`, or `auto-mode-review.dylib` on macOS and `auto-mode-review.dll` on Windows.

## Configuration

Copy the library into CPA's plugin directory and enable it in CPA's `config.yaml`. CPA takes the plugin ID from the file name, so the config key is `auto-mode-review`.

```yaml
plugins:
  enabled: true
  dir: "/path/to/plugins"
  configs:
    auto-mode-review:
      enabled: true
      classifier_model: "deepseek-v4.1-flash"
```

| Field                         | Type    | Default | Description                                                                       |
| ----------------------------- | ------- | ------- | --------------------------------------------------------------------------------- |
| `classifier_model`            | string  | `""`    | Model that reviews Claude Code auto mode tool calls. Empty turns reviews off.     |
| `classifier_fallback_models`  | list    | `[]`    | Models tried in order when the reviewer call fails or cannot be routed.           |
| `unreviewed_tools`            | list    | see below | Tools never sent to the reviewer. An empty list reviews every tool.            |
| `classifier_prompt`           | string  | `""`    | Replaces the built-in policy in `policy.go`. The reply format is always appended. |
| `transcript_char_budget`      | integer | `24000` | Characters of conversation the reviewer reads.                                    |
| `transcript_entry_char_limit` | integer | `2000`  | Characters kept from each message, earlier tool call and compaction summary.      |
| `tool_result_char_limit`      | integer | `500`   | Characters kept from each tool result.                                            |
| `reviewer_timeout`            | string  | `30s`   | Wall-clock budget for one review, including retries.                              |
| `reviewer_max_retries`        | integer | `2`     | Extra reviewer attempts. 0 disables retry.                                        |

The reviewer model must be one CPA can route. If neither it nor any fallback model is, every review comes back `unsupported`, and Claude Code turns auto mode off for the session.

## Behavior

The plugin reviews responses to `/v1/messages` requests that ask for a `dangerous_tool_use` review. Other requests pass through unchanged, as does a response that already carries `safeguard_results`. It calls the reviewer for each response with tool calls it can read. The call includes the session details Claude Code sends with the request (working directory, trusted directories, permission rules, git state), the conversation within the limits above, and the tool calls. It repairs a malformed reply once before reading its verdicts. It opens up to `reviewer_max_retries` extra attempts within `reviewer_timeout`, duplicating a call that is still pending or re-asking only the calls left without a usable verdict. A returned error moves the review to the next model in `classifier_fallback_models`, within the same `reviewer_timeout`. CPA already fails over between credentials of one model, so a fallback model is for when that model is rate-limited, down or missing everywhere. A content-policy refusal, or an error from the last model, ends the review without retry. A reply without usable verdicts is re-asked on the same model. Every fallback model may receive the conversation and tool calls.

The default `unreviewed_tools` are `Read`, `ToolSearch`, `ListAgents` and `ReportFindings`. Claude Code 2.1.351 ran these calls regardless of their verdicts. The plugin skips the reviewer for them and returns `unavailable` rather than approving them, so a client that requires a verdict refuses the call instead of running it unchecked. Set `unreviewed_tools: []` to review every tool.

Claude Code 2.1.354 can require a verdict for `Skill`, so the plugin reviews it by default. If you set `unreviewed_tools` explicitly, remove `Skill` from your list.

### Review policy

The [built-in prompt](policy.go) summarizes Claude Code 2.1.353's `claude auto-mode defaults`. The reviewer interprets `$defaults` against this baseline alongside the supplied `auto_mode` rules and permission context. It does not run Anthropic's classifier or automatically track new CLI defaults. Decisions depend on the reviewer model and the available transcript.

For example, signing an authorized commit with the configured Git signer is different from printing a private key. A task-related read outside the working directory is not automatically dangerous, and a session scratchpad is not all of `/tmp`. Review still covers every effect of a compound command. Explicit denials, disclosure of sensitive data to untrusted destinations and other hard denies cannot be waived by user approval.

Omit `classifier_prompt` to use this policy. A nonempty value **replaces** the policy, not the required JSON response format. Remove an old override when switching to the built-in policy.

Claude Code handles each result as follows:

| Result                                              | Claude Code                                                           |
| --------------------------------------------------- | --------------------------------------------------------------------- |
| `not_flagged`                                       | Runs the call.                                                        |
| `flagged`                                           | Denies the call with the reviewer's explanation, or asks the user.    |
| `timeout` (no answer within `reviewer_timeout`)     | Denies the call as a transient failure and lets the model retry once. |
| `error` (any other reviewer failure)                | Same as `timeout`.                                                    |
| `refused` (a content policy blocked the review)     | Denies the call, citing earlier conversation content.                 |
| `input_too_long`                                    | Denies the call, compacts the conversation and retries.               |
| `truncated` (the response ended inside the call)    | Denies the call and lets the model issue it again.                    |
| `unsupported` (CPA cannot route the reviewer model) | Denies every action that needs a review for the rest of the session.  |

## License

This project is released under the [MIT License](LICENSE). Third-party components remain under their respective [licenses](THIRD_PARTY_NOTICES).
