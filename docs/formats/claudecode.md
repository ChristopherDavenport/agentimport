# Claude Code

Claude Code writes one JSONL transcript per session, and one per
sub-agent beside it. The packages are `claudecode`, which reads the
format as it is, and `claudecode/convert`, which converts it.

## Where the format is specified

Nowhere. Anthropic does not document the transcript format and says it
changes between releases. The Agent SDK's typings call the union of
line types "CLI-internal and not part of the SDK API surface" and tell
adapters to treat lines as pass-through blobs (`SessionStoreEntry` in
`@anthropic-ai/claude-agent-sdk`'s `sdk.d.ts`). What the SDK does type
are near relatives: `SDKAssistantMessage`, `SDKUserMessage` and
`SDKCompactBoundaryMessage` are camel-to-snake twins of the transcript's
lines, and `ToolOutputSchemas` in `sdk-tools.d.ts` are the shapes of the
`toolUseResult` sidecar. The content blocks and usage are the Messages
API's own (`@anthropic-ai/sdk`).

This package was written from transcripts of Claude Code 2.1.271 to
2.1.300 and those typings. Older releases wrote shapes not seen there
(`summary` and `custom-title` lines, `redacted_thinking`, server tool
blocks); the reader keeps every member it does not type, and the
converter keeps every line type it does not know, so a line from
another release is carried rather than lost.

## Layout

```
~/.claude/projects/<project>/
  <session-id>.jsonl                      the main transcript
  <session-id>/subagents/
    agent-<agent-id>.jsonl                a sub-agent's transcript
    agent-<agent-id>.meta.json            its type, description, spawning call
    workflows/wf_<id>/                    one run of the Workflow tool
      agent-<agent-id>.jsonl              one of its agents' transcripts
      agent-<agent-id>.meta.json          its type and spawn depth
      journal.jsonl                       which agents started, what each returned
  <session-id>/tool-results/<id>.txt      tool output too large to inline
```

`<project>` is the working directory with `/` and `.` replaced by `-`.
Nested sub-agents sit in the same flat directory and name their parent
in `parentAgentId`. Files under `tool-results/` are not read: the
transcript's tool result names the file, and the conversion carries that
text as the model saw it.

## Reading

Every line is a JSON object with a `type`. `user`, `assistant`,
`attachment` and `system` lines are the conversation tree, linked by
`uuid` and `parentUuid`. Every other type is a side record: state the
CLI appends with no uuid, the last one written in force.

The reader's rules, which `claudecode.BuildTree` applies:

- **Index before linking.** A parent is sometimes written after its
  child.
- **Never order by timestamp.** Timestamps go backwards in most files:
  an assistant line carries the time its block finished, later lines
  the time they were written.
- **One response is many lines.** The CLI writes a line per content
  block; the lines of one API response share `message.id` and
  `requestId` and count `apiBlockIndex` from 0. They need not be
  contiguous, and each repeats the whole `usage`, so usage is taken
  once per response, from its last line that has it.
- **Tool results hang from their own call.** Each `tool_result` line's
  parent is the line holding its `tool_use`, while the next block of the
  response hangs from the line written last. The results of parallel
  calls are therefore dead ends on disk; the tree puts them back in
  their response.
- **Compaction relinks.** A `compact_boundary` line is a root on disk
  (`parentUuid` null) with `logicalParentUuid` naming the line the
  conversation was at; the summary hangs from it, and the lines kept
  verbatim are named in `compactMetadata.preservedSegment` and
  `preservedMessages` with their on-disk parents unchanged.
- **Torn lines.** Runs of NUL bytes and truncated objects occur
  mid-file, not only at the end. The reader removes NULs, records a line
  that still is not JSON, and goes on.
- **The current leaf** is the `leafUuid` of the last `last-prompt`
  record.

- **Lines between blocks.** A line written while a response streamed,
  on the chain from one of its blocks to the next (an attachment, a meta
  message), was sent in the user turn after the response's tool
  results. The tree keeps it in the response, after the results, so it
  stays on the path.
- **Shapes not typed.** A content block whose members do not have the
  types this package declares (a server tool result whose `content` is
  an object, a block that is null) is kept raw; a line whose members do
  not decode keeps its string envelope, so its place in the tree holds.

Sub-agents: an agent's lines carry `agentId` and the parent's
`sessionId`. Its meta file's `toolUseId` names the `Agent` call that
spawned it, and that call's `toolUseResult.agentId` names the agent.
Team members have no `toolUseId`; one is linked when a call's
`toolUseResult` (`status: teammate_spawned`) names it by `agent_id`,
which is the member's `name@teamName`. The call's `toolUseResult.status`
says whether it waited for the agent (`completed`) or only started it
(`async_launched`, `teammate_spawned`); with no status, the meta file's
`requestShape` says (`foreground` or `background`). A fork's transcript
starts with a `fork-context-ref` record: its context is the parent's
path up to `parentLastUuid`, by reference, and it opens with a copy of
the parent's response that spawned it.

### Workflow agents

The `Workflow` tool's agents have their transcripts a level deeper,
under `subagents/workflows/wf_<id>/`, with `agentType`
`workflow-subagent`. The run's `journal.jsonl` holds `started` and
`result` records, each with `agentId`, a `key` and, for a result, the
agent's structured `result`. The call's input is `{description,
script}`, `{args, scriptPath}` or `{args, name}`, and one run can start
dozens of agents.

This shape is as
[issue #54](https://github.com/ChristopherDavenport/agentimport/issues/54)
describes it; this package was not written from such a transcript. In
particular, **that the call's result names the run's directory has not
been seen on a real transcript**, so the first rule below may never
apply.

Each agent is a session of its own, with `parent_session` and the run's
name in the header member `claudecode:workflow`, which `-slim` keeps.
The call that launched it is found by, in this order:

1. The agent's meta file's `toolUseId`, when a transcript holds that
   call. When none does, rule 3 below does not apply.
2. The one `Workflow` call whose `tool_result`, or whose line's
   `toolUseResult`, holds the run's directory name whole, in any string.
   When several do, the first, if each later one names the run in its
   input, as a resume does, and the first does not.
3. When no result names the run, the session has one `Workflow` call and
   one run directory: that pair (`claudecode/workflow-inferred`).

Otherwise the agent has `parent_session` alone
(`claudecode/workflow-unmatched`): a `peer` link needs the `call_id` of
a call (RFC 0001, link), so there is none to write.

Calls are looked for in the main transcript and in the sub-agents
directly under `subagents/`. A `Workflow` call made by a workflow agent
is not matched, so its run's agents are `claudecode/workflow-unmatched`.
An agent's file named on the command line by itself, without its main
transcript, still converts as a session of its own with no parent; only
a directory walk skips it.

A matched agent has `spawned_by` and a `subsession` link carrying the
call's `call_id`, one link an agent, so that a reader of the parent's
cost counts the run's. The links follow the call's output and the output
names no leaf of theirs: it says the run was launched, and is no agent's
answer. An agent's session ID is `SubsessionID(parent,
"workflows/<run>/agent-<agent-id>")`, the same however its call was, or
was not, found.

A journal record is a `custom` entry, `ns` `claudecode:journal`, `data`
the record, at the end of its agent's session. One whose agent has no
transcript in the run is on the session of the call that launched the
run, or the main one (`claudecode/journal-unplaced`).

Anything else under `subagents/` is not read, and each such path is a
`claudecode/subagents-unread` finding with the number of files.
Symlinked directories are not entered. A directory or file under
`workflows/` that cannot be read (no permission, gone, a link to
nothing) is a `claudecode/subagents-unreadable` finding, and the rest of
the session is converted; a sub-agent's file directly under `subagents/`
that cannot be read fails the session. Past 100 paths, those that are
not understood are counted together; one that cannot be read always has a
finding of its own.

### What a parent's totals leave out

A reader that adds up delegated work follows `subsession` links, as
`agenteval report` does. An agent the call only started (a background
`Agent` call) or a team member is linked as a `peer`, and one no call is
known to have spawned is not linked at all, so **the parent's sub-agent
totals leave all of these out**. Their usage is in their own sessions,
which name the parent in `parent_session`.

## Mapping

| Native | Session | Notes |
| --- | --- | --- |
| main transcript | session, `id` the native session ID | `created_at` the earliest timestamp, `cwd` the first, `harness` `claude-code` and the first `version`; header members `agentimport:source` and `claudecode:envelope` (`entrypoint`, `userType`) |
| sub-agent the call waited for | session, `id` `SubsessionID(parent, call_id)`, `parent_session`, `spawned_by`; a `subsession` link before the call's output, which names the child's leaf in `parents` | meta file in header member `claudecode:agent_meta` |
| sub-agent the call only started, team member | session, same `id`, `parent_session` as provenance and no `spawned_by`; a `peer` link with `call_id` and `session` after the call's output | its work outlives the call, which is the RFC's test for a peer; the output is the CLI's acknowledgement that the agent started, and RFC 0001 reads an output that follows a link as the callee's answer, so the link comes after it and a reader concludes nothing of it |
| sub-agent no call spawned | session, `parent_session` alone, no link | |
| workflow agent | session, `parent_session`, `spawned_by`, header member `claudecode:workflow`; a `subsession` link with `call_id` after the call's output, which names no leaf | see *Workflow agents*; with no call found, `parent_session` alone |
| `journal.jsonl` record | `custom`, `ns` `claudecode:journal`, `data` the record, at the end of its agent's session | left out under Slim |
| first model below a root | `config` with `model`, first entry of the root | `requestedModel` when the line has it |
| model change between responses | `config` delta with `model` | |
| `cwd`, `gitBranch`, `version` | `env` with `cwd`; the branch on the checkout at `.` (`checkouts`, with a `vcs` of system git and no revision, which the entry's `vcs` repeats; git's `HEAD` for a detached HEAD is no branch), version in `claudecode:version` | written at a root and where any changes |
| user prompt | `item`, user `message` | `isMeta` lines are `visible: false`; `origin` is the item's `source` (below) |
| `isVisibleInTranscriptOnly` line, outside a compaction | `custom` | shown in the transcript, not sent |
| assistant `text` block | `item`, assistant `message` with `output_text` | one per block, as the provider replays them |
| assistant `thinking` block | `item`, `reasoning`: text as `summary_text`, signature in `encrypted_content` | entry member `claudecode:provider` |
| assistant `tool_use` block | `item`, `function_call`, input re-encoded as `arguments` | see arguments below |
| other assistant blocks | `item`, `anthropic.<type>` carrying `block` | the openresponses Anthropic provider's shape |
| a response's lines | `response` after its items: `response_id` the message id, `model` the one that answered, `status` from the stop reason, `usage` | native usage in `claudecode:usage`, `requestId` in `claudecode:request_id`, stop reason in `claudecode:stop_reason` |
| a hidden user message opening `Base directory for this skill:` | the `message` item, then an `agentskill:read` record (`name` the `Skill` call's `skill`, `location` the directory's `SKILL.md`, `bytes` and `sha256` of the message's text, `call_id` the `Skill` call that preceded it), after the message since the call's output comes first; see [Skill reads](README.md#skill-reads) | |
| `tool_result` | `item`, `function_call_output`, after the response, in call order; `is_error` the entry's `failed` | images as `input_image` data URLs; sidecar in `claudecode:tool_use_result` |
| refused call (`toolDenialKind` other than `interrupted`, or `permissionDecision.decision: reject`) | `decision` `reject` before the output: `by` `human` (the user), `agent` (the auto-mode classifier) or `policy` (a rule), `reason` the output's text | |
| approved call (`permissionDecision.decision: accept`) | kept in `claudecode:line` | a `proceed` the RFC asks a writer not to write without a hold or rewritten arguments |
| `stop_reason: refusal` | a `refusal` part in the last text message, or a message of its own, with `stop_details.explanation` or "The request was refused (category)." | as `providers/anthropic` does |
| line between two blocks of a response | its own mapping, after the response's outputs | |
| synthetic API-error line | `response`, `status: failed`, `error` the code and text | |
| attachment with rendered text | `item`, `message` in `renderedRole` (user when absent), `visible: false`; one composed from one instruction layer names it in `instructions_part`: `nested_memory` and a one-file `instructions` `{id: the file, source: agentsmd}` for a `Project`, `User`, `Local` or `Managed` file, or `agentmemory` for an `AutoMem` file, and none for another type, `skill_listing` `{source: agentskill}`; a message of several files names each in the order it holds them, the list form of format 0.18; one holding a file of an unknown type, or none, names none (`claudecode/instructions-layers`); Claude Code records no layer's trust, so the item carries none | payload in `claudecode:attachment`; a queued prompt's second rendering (`renderedInHumanTurn`) in `claudecode:line` |
| `prompt_snapshot` attachment, `api-request-shape` record | `config` delta: `instructions`, `tools_added`, `tools_removed` against the tools in force on the path | a server tool (a definition with a `type`) is an `anthropic.<type>` tool carrying it, as `providers/anthropic` sends one |
| `compact_boundary` and its summary | `compaction` under the logical parent: `summary` the summary message, `first_kept` the first preserved line, `config` the settings in force, `tokens_before` | metadata in `claudecode:compact_metadata` |
| `ai-title`, `custom-title`, `summary` | `info` with `name` | kind in `claudecode:title_kind` |
| last `last-prompt` | the leaf: the end of the unit holding `leafUuid` (a response's last output), with a `leaf` label unless it is the file's last entry | |
| other side records, system lines, attachments with nothing rendered | `custom`, `ns` `claudecode`, `data` the line | under Slim an attachment with nothing rendered is left out (`claudecode/attachment-unrendered`) |
| every line | its uuid in member `claudecode:uuid` of each entry made from it; members not mapped in `claudecode:line`, a message's in `claudecode:message`, a block's in `claudecode:block` | |

**Arguments.** `content[].input` is the input after the CLI normalised
it; `wireToolInputs` holds what the model wrote. When a
`prompt_snapshot` says `echoWireToolInputs`, the CLI replays the model's
version in later requests, so that is the call's `arguments` and the
normalised input is `claudecode:input`; otherwise the normalised input
is the arguments and the model's is `claudecode:wire_input`.

**Sources.** A prompt's `origin` (how it arrived: `human`, `peer`,
`task-notification`, `coordinator`) is the item's `source` trigger:
`kind` the origin's kind, `ref` the agent or task that sent it
(`senderTaskId`, `from` or `runId`, the native agent ID for a peer's
report), `source` `claudecode`, and the origin's other members as the
trigger's own. A background agent reports back this way, after its
call's output, so the report names the agent and the `peer` link names
the agent's session. Kind `human` is the person's words (format 0.21),
so it is written only on a prompt the person gave: one Claude Code
composed (`isMeta`, a compact summary, or `promptSource` `system`)
whose origin says `human` has the kind `system` instead, Claude Code's
own term for it, and its `origin` stays in `claudecode:line`
(`claudecode/composed-human`). A prompt with no `origin`, as Claude
Code wrote before it had one, has no `source` and makes no claim.

**Model switches.** A model change is a `config` delta with the new
model and no `omit`. Claude Code keeps the earlier model's thinking in
the request when it switches (the one switch in the transcripts
surveyed drops nothing), and the Messages API ignores thinking blocks
of earlier turns itself. What Claude Code does drop, it drops within
one model, by request index (`input_transformations`
`thinking_dropped`, `prefix_binding_mismatch`); that is reported, since
the converter does not rebuild the request to name the entries.

**Usage.** Anthropic's `input_tokens` excludes cached tokens. As the
provider does, `input_tokens` is input + cache read + cache creation,
`cached_tokens` is cache read and `reasoning_tokens` is
`output_tokens_details.thinking_tokens`. The cache creation is
`openresponses-experimental.cache_write_tokens`, and its split by TTL from
`cache_creation` (`ephemeral_5m_input_tokens` the `5m` entry,
`ephemeral_1h_input_tokens` the `1h`, an entry that wrote nothing left
out) is `openresponses-experimental.cache_write_tokens_by_ttl`, when the
split adds up to the count. Server tool counts, service tier and the
rest stay in `claudecode:usage`, the native usage whole.

## Identity

The native members this converter carries into the session that
identify a person, an account or organization, a machine or the native
session, and where each lands. A report lists them by path and count
under `agentimport/identity`, never by value, so a redaction can
harvest the values from the original and check its output for them
(RFC 0001, Conformance).

| Member | Lands in | Names |
| --- | --- | --- |
| `sessionId` | the header's `id`; every custom entry's `data`, which holds the line | the native session |
| `agentId` | a sub-agent session's header, `agentimport:source`'s `native_id`; a workflow journal record's custom entry | the native sub-agent |
| `cwd` | the header's `cwd`; every custom entry's `data` | the user's home directory, through the project path |
| `attachment.organizationUuid` | a `credential_org` attachment's custom entry (`claudecode/attachment-unrendered`); left out under Slim | the account's organization |
| `attachment.context.userEmail` | a `session_context` attachment's `claudecode:attachment`, and the text of the message it rendered, under Slim too | the account's email |
| `params.safeguards[].classifier_context.user_identity` | an `api-request` record's custom entry (`claudecode/request-log`); left out under Slim | the login name |
| `params.safeguards[].classifier_context.home_dir` | the same | the home directory |
| `attachment.path` | a `nested_memory` message's `instructions_part` `id` | the home directory, through the file's path |
| `attachment.files[].path` | a one-file `instructions` message's `instructions_part` `id` | the home directory, through the file's path |
| `message.content (skill base directory)` | an `agentskill:read` record's `location` | the home directory, through the skill's path |

A sub-agent is named in the report by its place among the session's
(`subagents/agent-#<n>`), and a workflow run by its place among the runs
(`subagents/workflows/#<n>`), never by its ID. The command's own listing of
what it read and wrote (`-report json`'s `path`, and `written`'s `id`
and `file`) names input files and sessions, which carry the native
session ID and the dash-encoded home directory: it is the command's
record for its user, not the conversion's report, whose groups are what
to share.

Paths built from the session ID and the dash-encoded project directory
(`scratchpadDirectory`, `tool_results_dir`, a task's output file) stand
in tool inputs and outputs, which the model saw, and are not listed.

## Extension types

Open Responses carries types outside its spec as slug-prefixed
extensions, kept verbatim. The converter writes these, all prefixed
`anthropic.` because the Messages API defines them, and all shaped as
`openresponses/providers/anthropic` shapes them, `{"type":
"anthropic.<type>", "block": <the native block>}`:

| Extension | Kind | Written for |
| --- | --- | --- |
| `anthropic.<block type>` | item | an assistant block with no Responses item: `redacted_thinking`, `server_tool_use`, `web_search_tool_result` and the other server tool blocks, and any block type newer than the converter |
| `anthropic.<block type>` | content part | a user or tool-result block with no input part: `tool_reference` (a deferred tool loaded by ToolSearch), and any block whose members do not fit its type |
| `anthropic.<tool type>` | tool | a server tool definition in a request snapshot |

`providers/anthropic` sends the items and tools back as the blocks they
carry. It has no content part extensions yet, so a session holding one
(every ToolSearch result) does not replay through it until it does.

## Findings

Every code the converter reports. Kinds are those of `agentimport`:
`gap` (the session format has no place for it), `dropped`, `lossy`,
`kept` (a namespaced extension) and `repaired`. With `Options.Slim`,
the codes marked "kept, or dropped" are dropped instead.

| Code | Kind | Meaning |
| --- | --- | --- |
| `agentimport/provenance` | kept | Once per session: the import is recorded in the header member `agentimport:source`. |
| `agentimport/reasoning-provider` | gap | A thinking signature is in `encrypted_content`, which says nothing of the provider that can replay it; the entry carries `claudecode:provider`. |
| `agentimport/tool-error` | lossy | A tool result had `is_error`, which the model was sent; the output's entry is `failed`, and `function_call_output` has no error flag a request carries (Open Responses), so a rebuilt request does not send it. |
| `agentimport/usage-detail` | kept | A response's usage has members Responses usage lacks (the service tier, server tool use); the native usage is `claudecode:usage`. |
| `claudecode/checkout-at-cwd` | lossy | The git branch is the branch of the checkout listed at `.`, the working directory: Claude Code records no repository root, so a session run below the root lists its working directory as the checkout's top. |
| `claudecode/instructions-layers` | lossy | An `instructions` attachment holds a file of a type Claude Code is not known to write, a file with no path, or a path twice, so `instructions_part` names no layer of it. |
| `claudecode/extension-part` | kept | A user or tool-result block with no Open Responses input part (`tool_reference`, a block kept raw) is the extension part `anthropic.<type>` carrying it; see *Extension types*. |
| `claudecode/agent-meta` | kept, or dropped | A sub-agent's meta file is the header member `claudecode:agent_meta`. |
| `claudecode/agent-meta-only` | dropped | A sub-agent has a meta file and no transcript: it never wrote a line. |
| `claudecode/agent-unlinked` | lossy | No call in the transcripts spawned the agent (team members with no spawning call); its session names the parent in `parent_session` alone, with no link. |
| `claudecode/anthropic-block` | kept | An assistant block with no Responses item (`redacted_thinking`, server tools, newer blocks) is an `anthropic.<type>` item carrying it. |
| `claudecode/agent-meta-undecodable` | kept, or dropped | A sub-agent's meta file does not decode; it is kept whole as `claudecode:agent_meta` when it is JSON, and the agent is linked as one without a meta file. |
| `claudecode/alternate-rendering` | lossy | A queued prompt's attachment carries a second rendering, for a new turn; the first, which the requests Claude Code logs hold, is the message, the other is in `claudecode:line`. |
| `claudecode/attachment` | kept, or dropped | An attachment's payload, beside the message its rendering became, is `claudecode:attachment`. |
| `claudecode/block-members` | kept, or dropped | Members of a content block or a rendering the item does not carry (a tool_use's `caller`, a text's `citations`) are `claudecode:block`, `claudecode:blocks` or `claudecode:rendered`. |
| `claudecode/attachment-unrendered` | kept, or dropped | An attachment that rendered nothing into the request (`credential_org`, `deferred_tools_record` and the like) is a custom entry; under Slim it is left out, since the model never saw it, and a line naming it as its parent continues from where it stood. |
| `claudecode/call-id-renamed` | repaired | A tool_use ID another call of the session holds was renamed; the native one is `claudecode:call_id`. |
| `claudecode/compact-metadata` | kept, or dropped | A compaction's metadata is `claudecode:compact_metadata`. |
| `claudecode/compaction-kept` | lossy | A compaction preserved no line on the path; `first_kept` is the entry before the compaction, the least the format can keep. |
| `claudecode/compaction-unmapped` | kept | A compact boundary without its summary or its logical parent is a custom entry. |
| `claudecode/dangling-parent` | repaired | A line's parent is not in the transcript; the line starts a root. |
| `claudecode/duplicate-result` | kept | A result line none of whose results its response could take (a second result for a call, or another response's) is a custom entry. |
| `claudecode/empty-line` | dropped | An assistant line with no content block. |
| `claudecode/file-history` | kept, or dropped | A `file-history-snapshot` or `file-history-delta` record (rewind checkpoints) is a custom entry. |
| `claudecode/fork-copied-response` | lossy | A fork's copy of the parent's response has no usage on its response entry, so the call counts once; the usage is in `claudecode:usage` and `claudecode:copied` marks it. |
| `claudecode/journal-unplaced` | lossy | A workflow journal record's agent has no transcript in the run; the record is on the parent's session. |
| `claudecode/subagents-unread` | dropped | A file or directory under `subagents/` the reader does not understand is not read; the finding names it and counts its files. |
| `claudecode/subagents-unreadable` | dropped | A file or directory under `subagents/workflows/` could not be read and is not converted; the finding names it and says why. Its lines are not in the tally, which counts lines read. |
| `claudecode/workflow` | kept | A workflow agent's run is the header member `claudecode:workflow`. |
| `claudecode/workflow-inferred` | lossy | No result names a workflow run; it is linked to the session's one `Workflow` call because there is no other call and no other run. |
| `claudecode/workflow-journal` | kept, or dropped | A record of a workflow's `journal.jsonl` is a `claudecode:journal` custom entry. |
| `claudecode/workflow-unmatched` | lossy | No `Workflow` call is known to have launched a workflow agent's run; its session names the parent in `parent_session` alone, with no link. |
| `claudecode/fork-context` | lossy | A fork's `fork-context-ref` is a custom entry; the context the fork inherited, the parent's path, is not in its session. |
| `claudecode/invalid-input` | lossy | A tool_use input that is not JSON is recorded as `{}`. |
| `claudecode/last-prompt` | dropped | A `last-prompt` record repeats a user message; the last one's leaf decides the session's leaf. |
| `claudecode/line-members` | kept, or dropped | A line's members the conversion does not map (`promptId`, `origin`, `permissionDecision` and the like) are `claudecode:line`. |
| `claudecode/malformed-line` | repaired | A line that is not JSON was skipped. |
| `claudecode/message-members` | kept, or dropped | Members of an assistant message beyond content, id, model, stop reason and usage are `claudecode:message` on the response. |
| `claudecode/no-message` | kept | A user or assistant line with no message is a custom entry. |
| `claudecode/null-block` | dropped | A content block that is not an object (null) is left out. |
| `claudecode/no-stop-reason` | lossy | No line of a response carries a stop reason (it is written before the API reports one); the response has no status. |
| `claudecode/no-timestamp` | lossy | The transcript has no timestamp; `created_at` is the epoch. |
| `claudecode/normalised-input` | kept | The call's arguments are the model's, which the CLI echoes; the CLI's normalised input is `claudecode:input`. |
| `claudecode/nul-bytes` | repaired | NUL bytes were removed from a line. |
| `claudecode/orphan-result` | kept | A tool result for a call not in the transcript is a custom entry. |
| `claudecode/parent-cycle` | repaired | Parent links formed a cycle; the line starts a root. |
| `claudecode/request-log` | kept, or dropped | An `api-request` or `api-request-blob` record (2.1.300's log of each request) is a custom entry. |
| `claudecode/request-snapshot` | lossy | A `prompt_snapshot` or `api-request-shape` is a config delta: the system blocks are joined into one instructions string, and requests before it record no instructions. |
| `claudecode/server-tool` | kept | A server tool definition is an `anthropic.<type>` tool carrying it. |
| `claudecode/side-record` | kept | A side record with no core entry (`mode`, `permission-mode`, `queue-operation`, `pr-link`, `cost-state` and the like) is a custom entry. |
| `claudecode/side-record-repeat` | dropped | A side record restating the value in force. |
| `claudecode/stop-reason` | lossy | A stop reason with no response status; the response has none. |
| `claudecode/synthetic-line` | kept | A line the CLI wrote inside a model response is a custom entry. |
| `claudecode/system-line` | kept | A `system` line (`turn_duration`, `local_command`, `away_summary` and the like) is a custom entry. |
| `claudecode/thinking-dropped` | lossy | The CLI left earlier thinking blocks out of a request (`input_transformations`); the path holds them, and the request the transformation names by index is not rebuilt to say which entries. |
| `claudecode/thinking-empty` | lossy | A thinking block with neither text nor signature is an empty reasoning item. |
| `claudecode/composed-human` | repaired | A message Claude Code composed (`isMeta`, a compact summary, or `promptSource` `system`) carries `origin.kind` `human`; its source kind is `system`, since `human` says the person wrote it, and the origin is kept in `claudecode:line`. |
| `claudecode/transcript-only` | kept | A line marked `isVisibleInTranscriptOnly`, outside a compaction, was shown and not sent; it is a custom entry. |
| `claudecode/tool-use-result` | kept, or dropped | The `toolUseResult` sidecar, the tool's structured output the model never saw, is `claudecode:tool_use_result`. |
| `claudecode/undecodable-line` | kept | A line that is JSON but not of its type's shape is a custom entry. |
| `claudecode/unplaced-result` | dropped | A result block on a line whose other results were written answers no call of that response (a second result for a call, or another response's); it is left out. |
| `claudecode/unknown-line-type` | kept | A line of a type the converter does not know is a custom entry. |
| `claudecode/unreached` | dropped | A line the conversion did not reach; a converter bug. |
| `claudecode/version-change` | kept | Claude Code changed version mid-session; the env entry written there carries the new one in `claudecode:version`. |
| `claudecode/usage-snapshots` | lossy | The lines of one response carry different usage; the last is used. |
| `claudecode/wire-input` | kept | The call's arguments are the CLI's normalised input; what the model wrote is `claudecode:wire_input`. |
