# The metering contract

What a consumer sends the relay so its spend can be attributed and priced. The
goal is that a consumer writes to this **once** and never changes again: new
billing dimensions are taught to the relay, not pushed out to every caller.

## Headers

All are optional and all are stripped before the request reaches the provider.

| Header | Purpose |
|---|---|
| `X-Usage-Tenant` | who owns the spend (`backend`, `voice_agent`). Ignored when auth is on: the key decides |
| `X-Usage-Module` | which service made the call (`dictionary`, `pronunciation`) |
| `X-Usage-Feature` | finer label within the module (`term_generation`) |
| `X-Usage-User` | the end user the call is on behalf of |
| `X-Usage-Entity-Type` | what kind of unit of work the call belongs to (`session`, `agent_session`, `channel`) — low-cardinality, the dashboard filters on it |
| `X-Usage-Entity-Id` | which one; every call carrying the same pair is summed as one unit (a coaching session, a call's transcription plus its reports) |
| `X-Usage-Session` | **deprecated** — read as entity `("session", id)` for consumers not yet upgraded; an explicit entity wins. Removed once no consumer sends it |
| `X-Usage-Model` | model id, **only** when the response won't name one |
| `X-Usage-Request` | the request's parameters as JSON, minus binary payloads |
| `X-Usage-Attrs` | your own dimensions, `key=value,key=value` (`location=3f2a…,plan=pro`). See below |

### `X-Usage-Attrs` — dimensions of your own

For what the fixed columns do not name: a store's location, a plan, a region.
Stored in `usage_events.attrs` (JSONB, GIN-indexed) and grouped in SQL as
`attrs->>'location'`, filtered as `attrs @> '{"location":"…"}'`.

- Keys: `[a-z][a-z0-9_]{0,39}`, at most 10 per call. Names a fixed column
  already owns (`tenant`, `user`, `feature`, `module`, `entity_type`,
  `entity_id`, `session`, `provider`, `model`) are refused.
- Values: 1-128 of `[A-Za-z0-9._:@/-]`: ids, not prose. No spaces, so no
  free text, names or prompts end up in the ledger.
- An invalid pair is dropped and the call is still relayed and metered; the
  relay logs `usage attrs dropped` with the key and reason, never the value.
- Same names in the other channels: query `usage_attrs=location%3D…`, or
  `usage_attrs` inside the path segment. On `POST /v1/usage/events`, an
  `"attrs": {"location": "…"}` object per event, under the same rules.

## `X-Usage-Request` — "what you sent, minus the bytes"

Some billable facts are knowable only to the caller:

- **ElevenLabs Scribe** bills on input audio duration and reports none. The
  relay reconstructs it from word timings, which runs ~13% under (measured:
  2.739s inferred against 3.16s of real audio). The caller decoded that audio
  and knows its true length.
- **ElevenLabs `keyterms`** adds a 20% surcharge and leaves no trace in the
  response. It lives in a multipart form wrapping an audio file up to 5GB, which
  cannot be buffered to read one field.
- **Whisper's** `verbose_json` names no model.

So send the parameters you already built, serialised, with any file/audio field
omitted:

```http
X-Usage-Request: {"model_id":"scribe_v1","audio_seconds":12.4,"keyterms":["mitosis"],"diarize":true}
```

**Unknown keys are kept, not rejected.** They are stored in
`usage_events.metadata` and can be mined later. That is the extension point:
when a provider adds a billing dimension, the relay learns to read a key you are
already sending — no consumer redeploy.

### Keys the relay currently bills on

| Key | Effect |
|---|---|
| `audio_seconds` | STT duration, when the provider reports none |
| `characters` | TTS character count, when not derivable from the body |
| `model` | model id, when the response omits it |
| `channels` | multichannel STT — each channel bills at full duration |
| `keyterms` | ElevenLabs +20%; >100 terms also floors duration at 20s |
| `entity_detection`, `entity_redaction` | ElevenLabs +30% (bool, string or list) |
| `detect_speaker_roles` | ElevenLabs +10% |

### The safety rule

**A hint can never overwrite a quantity the provider measured.** It may only

1. fill a gap the provider left, or
2. replace a value the *relay itself inferred* (currently only Scribe's duration).

This is what makes it safe to accept billing input from a consumer: a wrong or
malicious hint cannot understate a bill that Deepgram's reported duration or
OpenAI's token counts already established. It is enforced in
`extract.Hints.Apply` and pinned by `TestHintsCannotOverwriteMeasuredValues`.

A hint also cannot double-charge a surcharge the response already revealed — the
two views are reconciled by taking the higher, not by summing.

## What is measured vs. inferred

Trust these differently when reconciling against an invoice.

| Provider | Quantity | Source |
|---|---|---|
| OpenAI (LLM) | tokens | reported |
| Gemini | tokens incl. thoughts, cached, tool-use | reported |
| Anthropic | tokens: plain, cache read, cache write (5 min / 1 h), output incl. thinking | reported |
| OpenAI Whisper | `usage.seconds` — what OpenAI charges, rounded up | reported |
| OpenAI gpt-4o-transcribe | tokens | reported |
| Deepgram | `metadata.duration` × channels | reported |
| ElevenLabs TTS | characters in the request text (runes) | derived from request |
| **ElevenLabs Scribe** | **last word timing — a FLOOR** | **inferred; send `audio_seconds`** |

Anthropic's `input_tokens` counts only the plain part of the prompt. The relay
records `input_tokens` as the sum `input_tokens + cache_read_input_tokens +
cache_creation_input_tokens`, so it is the whole prompt as it is for every other
provider; `cached_input_tokens` is the cache read, and `cache_write_input_tokens`
/ `cache_write_1h_input_tokens` are the writes. A stream starts from
`message_start` (the prompt) and each later `message_delta` replaces the fields
it carries, so output is the last cumulative count. A stream cut before any
`message_delta` is billed for the prompt and the token or two of output
`message_start` reports.

Claude Haiku 5.5 bills a prompt over 100K tokens at 5x its short-prompt rates.
`pricing.toml` holds one rate per model, the short one, so such a call is
**under-billed**; its token counts are still exact.

Only `POST /v1/messages` is metered on the Anthropic route. Paid server tools
(`usage.server_tool_use`, e.g. web search) are not priced, and the Message
Batches API is relayed but not metered: its results arrive later as JSONL, and
its calls log as unmetered. Use `/v1/usage/events` for either until they are.

Only the Scribe row is approximate, and only until a caller supplies
`audio_seconds`. Rows carrying a hint keep it verbatim in `metadata`, so a cost
derived from a claim can always be audited against the claim.

## Unpriced is not free

A model with no entry in `pricing.toml` records `cost_usd = 0` with
`cost_known = false` and logs a warning. Never read a 0 without checking
`cost_known` — `usage.Totals` reports `UnpricedCalls` for exactly this reason.

## `X-Relay-Error` — responses the relay wrote itself

A response that carries `X-Relay-Error` was written by the relay, not passed
through from the provider. A caller with a direct path to the provider can use
it to decide whether to fall back. The values are stable:

| Status | `X-Relay-Error` | Did the provider see the request? |
|---|---|---|
| 401 | `unauthorized` | no: caller key missing or wrong |
| 404 | `unknown_provider` | no: no such `/v1/relay/<provider>` |
| 503 | `no_credential` | no: the relay holds no key for that provider |
| 502 | `upstream_dial` | no: the connection to the provider could not be opened |
| 502 | `upstream_error` | **maybe**: the round trip failed after the request may have been sent. Do not repeat it |
| 500 | `websocket_unsupported` | no (WebSocket only) |

A response **without** the header came from the provider, whatever its status.

A 200 from which the extractor read no usage is relayed unchanged and logged
at WARN as `unmetered response: 200 carried no usage`, with `path`, `tenant`,
`module`, `feature` and `stream`. Count that message to alert on lost metering.
