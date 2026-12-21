# stt-router

A self-hosted speech-to-text account router. It is like CLIProxyAPI, but for speech-to-text.

You run one small binary on your machine. Your apps send OpenAI-style transcription requests to it. The router sends each request to one of your provider accounts (Groq, OpenAI, ElevenLabs, Microsoft MAI-Transcribe-2.5 on Azure Speech, or any OpenAI-compatible server). When an account hits a rate limit, a quota, or an error, the router puts that account in a cooldown and tries the next account or the next provider.

## Features

- One static Go binary, standard library only. Linux first; it also builds for macOS and Windows.
- OpenAI-compatible `POST /v1/audio/transcriptions`, so OpenAI SDKs and tools work without changes.
- A Realtime transcription WebSocket at `GET /v1/realtime` for live audio, with a simple energy VAD. Each turn is one normal batch request.
- OpenAI-compatible `POST /v1/chat/completions` for transcript cleanup with an LLM. It has the same fallback chains, account rotation, and cooldowns, and each upstream model has its own cooldown. OpenAI-compatible providers and Anthropic Claude (Messages API) can serve it.
- All five response formats (`json`, `text`, `verbose_json`, `srt`, `vtt`) for every provider. The router makes the subtitles itself, so `srt` and `vtt` also work with Groq and ElevenLabs.
- ElevenLabs Scribe mapped to the OpenAI shapes, with word timestamps, speakers, and segments.
- Microsoft MAI-Transcribe-2.5 through the Azure Speech fast transcription API, mapped the same way.
- Model names with fallback chains, for example `auto` = Groq first, then ElevenLabs.
- Least recently used choice among accounts, with weights, concurrency limits, and per-account file size limits.
- Long PCM WAV uploads are split at silences into parts that fit the file size limit, sent in parallel, and joined into one response.
- A progress file for a desktop indicator, for batch requests from the local computer.
- Cooldowns from `Retry-After`, from "try again in 1m2.5s" text, or exponential backoff. Bad keys are marked invalid.
- Cooldowns, counters, and the request log survive a restart.
- The upload is read once and replayed for each attempt. It is never decoded or re-encoded, unless an `azure-speech` group sets `convert: "ffmpeg"`.
- A built-in dashboard that answers "is it working, and if not, what do I do?" first. Agents use the management API.

## Quick start

### Build

With Docker (no Go needed on the host):

```sh
make docker-build        # writes ./stt-router
./stt-router -version
```

With Go 1.24 or later:

```sh
make build
```

Other targets: `make test`, `make bench`, `make docker-test` (vet, gofmt, tests, and the race detector in Docker).

To build for another OS, set `GOOS` and `GOARCH`, for example `GOOS=windows GOARCH=amd64 make build`.

### First run

```sh
./stt-router
```

At the first start the router:

1. Creates `~/.config/stt-router/config.json` (mode 0600, directory 0700) with a Groq group, an ElevenLabs group, no accounts, and three models.
2. Generates a management key, saves it in the config, and prints it once on stdout.
3. Listens on `http://127.0.0.1:8330`.

Open `http://127.0.0.1:8330/` and sign in with the management key.

### Add accounts

In the dashboard, open Setup, Accounts, and click "Add account" in a provider group. Or edit the config file and restart. See `config.example.json` for a full example.

You can keep keys out of the config file. A key value `env:NAME` reads the key from the environment variable `NAME`.

### Send a request

```sh
curl http://127.0.0.1:8330/v1/audio/transcriptions \
  -F file=@meeting.mp3 \
  -F model=auto \
  -F response_format=srt
```

If you set client keys, add `-H "Authorization: Bearer <client key>"`.

### Use an OpenAI SDK

Point the SDK base URL at the router. The SDK needs some API key; use a client key, or any text when no client keys are set.

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8330/v1", api_key="sk-your-client-key")
with open("meeting.mp3", "rb") as f:
    srt = client.audio.transcriptions.create(model="auto", file=f, response_format="srt")
print(srt)
```

```js
import OpenAI from "openai";
import fs from "node:fs";

const client = new OpenAI({ baseURL: "http://127.0.0.1:8330/v1", apiKey: "sk-your-client-key" });
const r = await client.audio.transcriptions.create({ model: "auto", file: fs.createReadStream("meeting.mp3") });
console.log(r.text);
```

### Run as a service

`deploy/stt-router.service` is a systemd user unit. The install steps are in the file.

## Commands

```sh
stt-router              # run the router
stt-router dashboard    # open the dashboard and copy the management key to the clipboard
stt-router status       # also: start, stop, restart (systemd user service, Linux)
stt-router logs         # follow the service log (Linux)
stt-router version
stt-router help
```

`dashboard` needs `wl-copy`, `xclip` or `xsel` on Linux for the clipboard. It never prints the key. Options such as `-config` go before the command.

## Client API

| Method and path | Description |
| --- | --- |
| `POST /v1/audio/transcriptions` | Transcribe an upload (multipart form). |
| `POST /v1/chat/completions` | Clean up a transcript with an LLM (JSON body, no streaming). See "Chat completions". |
| `GET /v1/realtime` | Live transcription over a WebSocket (see below). |
| `GET /v1/models` | The model names this router serves. |
| `GET /healthz` | Always `200` with `{"status":"ok"}`. No auth. |

Form fields of `/v1/audio/transcriptions`:

| Field | Notes |
| --- | --- |
| `file` | Required. Any audio or video format the upstream accepts. |
| `model` | Required. A model name from the config `models`. |
| `language` | Optional. Sent as `language` (OpenAI type), `language_code` (ElevenLabs), or `locales` (Azure Speech). |
| `prompt` | Optional. OpenAI type only. |
| `temperature` | Optional number. |
| `response_format` | `json` (default), `text`, `verbose_json`, `srt`, `vtt`. |
| `timestamp_granularities[]` | `segment`, `word`. With `word`, the router asks the upstream for word timestamps. |
| other fields | Passed to the upstream when its type knows them. ElevenLabs: `diarize`, `num_speakers`, `diarization_threshold`, `tag_audio_events`, `keyterms`, `seed`, `file_format`. Azure Speech: `diarize`, `num_speakers`, `keyterms`, `transcribe_style` (see below). Repeated values are kept. Other fields are dropped. |

Errors use the OpenAI error shape:

```json
{"error": {"message": "...", "type": "invalid_request_error", "param": null, "code": "..."}}
```

| Status | When |
| --- | --- |
| 400 | Bad form: no file, no model, bad `response_format`, or bad `temperature`. Also a format that every account refuses (`plain_json`), a bad `num_speakers` for Azure Speech, and audio that `ffmpeg` could not convert when no other target is left (`invalid_audio`). |
| 401 | Missing or wrong client key. |
| 404 | Unknown model. |
| 413 | Upload over `max_upload_mb`, or over the `max_file_mb` of every account, or every account that got it answered 413. |
| 415 | `unsupported_media_type`: no target can take the audio format. Only `azure-speech` targets refuse formats (they take WAV, MP3 and FLAC). |
| 429 | All accounts are cooling down or busy. `Retry-After` is the soonest cooldown end, in seconds. |
| 503 | No enabled account for the model. |
| other 4xx | The upstream refused the request (bad audio, bad parameter). The upstream error is passed through. |

## Long WAV uploads

A long recording can be bigger than the file size limit of the preferred provider (the Groq free tier takes 25 MB, about 13 minutes of 16 kHz mono WAV). The router splits such an upload, so it stays on that provider. No client change is necessary.

- When: the upload is a 16-bit PCM WAV, mono or stereo (the router reads the RIFF chunks in any order), and it is bigger than the split limit. The split limit is 95 % of the smallest `max_file_mb` of the enabled accounts of the first target of the model. Without such a limit, the router does not split. Other formats go as they are.
- Where: each part is at most the split limit and at most 10 minutes. Near each maximum cut point, the router looks back up to 30 s for the quietest 100 ms (with the VAD energy measure) and cuts there, on a sample frame. Each part is a WAV of its own: a new header and a range of the original samples. Parts do not overlap.
- How: each part goes through the normal routing (targets in order, account rotation, cooldowns, `max_file_mb`, `convert`, fallback). The parts run in parallel, at most one per enabled account of the first target. Each part gets the fields of the client, `prompt` too. A part without speech (no 100 ms of speech frames for the VAD) is not sent, because Whisper invents text on silence. Its time still counts.
- Result: the router joins the parts in order into one transcript. The text is joined with one space. Segment and word times move by the start time of the part, from the WAV format. Segment ids run on. The duration is the sum. The response has the `response_format` of the client and looks like a normal response.
- Failure: if one part fails after all fallbacks, the request fails with the error of that part, and the router stops the other parts. It never returns part of the text.
- Log: one log entry per client request. `attempts` is the sum over the parts, the provider and account are those of the last part, and the audio seconds count once. A failure has the part number in the error.

## Progress file (desktop)

For a `POST /v1/audio/transcriptions` request from a loopback peer address, the router writes the progress to `$XDG_RUNTIME_DIR/stt-router/progress.json`. A desktop indicator can watch this file (for example with `Gio.FileMonitor`) and needs no polling. The router does not write the file for the realtime endpoint, for chat completions, or for clients on other computers. Without `XDG_RUNTIME_DIR`, it writes no file.

```json
{"id": "9f86d081884c7d65", "state": "transcribing", "parts_done": 2, "parts_total": 7,
 "audio_seconds": 3780.5, "started_at": "2026-12-17T10:00:00.000+01:00",
 "updated_at": "2026-12-17T10:00:41.250+01:00"}
```

| Field | Meaning |
| --- | --- |
| `id` | 16 random hex characters, one per request. |
| `state` | `transcribing`, `retrying` (an attempt failed and the router tries another account or target), `done`, or `failed`. |
| `parts_done`, `parts_total` | Finished parts and all parts. `parts_total` is 1 when the upload is not split. |
| `audio_seconds` | Length of the whole upload, from the WAV header. `0` when the upload is not a WAV. |
| `started_at`, `updated_at` | RFC 3339 times with milliseconds. |
| `error` | Only with `failed`: a short text. It never contains a key. |

- The router writes when routing starts, after each finished part, when an attempt fails and it retries, and at the end. It writes at most about 4 times per second for one request.
- Each write is atomic: a temp file in the same directory, then a rename. The directory has mode 0700 and the file mode 0600.
- 10 seconds after the final state, the router removes the file if it still has the same `id`. At shutdown, the router removes a file that one of its requests wrote.
- When two local requests overlap, the newest one owns the file and the older one stops writing to it.
- A failed write goes to the log once and never fails the request.

## Realtime (WebSocket)

The realtime endpoint gives live transcription for apps such as OpenWhispr. Each turn of speech becomes one normal batch request, so the model chains, accounts, cooldowns, request log, and totals are the same as for `/v1/audio/transcriptions`.

URL: `ws://127.0.0.1:8330/v1/realtime?intent=transcription`. Send the client key as `Authorization: Bearer <key>`, the same rule as the batch API. A request without an Upgrade header answers `426`. A query parameter `model=<name>` sets the router model; without it, the session's `transcription.model` is used when the router serves that name, else `auto`.

Events from the client:

| Event | Meaning |
| --- | --- |
| `session.update` | Optional. Sets the rate (8000 to 48000, default 24000), `transcription.model` and `transcription.language`, and `turn_detection` (`server_vad` with `threshold`, `silence_duration_ms`, `prefix_padding_ms`, or `null` for no VAD). |
| `input_audio_buffer.append` | Base64 of 16-bit little-endian mono PCM at the session rate. |
| `input_audio_buffer.commit` | Ends the current turn at once. |

Events from the server: `session.created`, `session.updated`, `input_audio_buffer.speech_started`, `input_audio_buffer.speech_stopped`, `input_audio_buffer.committed`, `conversation.item.input_audio_transcription.completed` (`item_id`, `transcript`), `conversation.item.input_audio_transcription.failed` (`item_id`, `error`), and `error`. A commit with no speech answers an `error` with code `input_audio_buffer_commit_empty`. There are no `delta` events.

VAD rule: frames of 20 ms, by RMS energy. A frame is speech when its RMS is above `max(-45 dBFS, 3x the noise floor)`. The noise floor adapts slowly on frames that are not speech. A turn starts after 100 ms of speech frames. It ends after `silence_duration_ms` of non-speech (default 600). It keeps `prefix_padding_ms` of audio before the start (default 500). A turn is cut at 15 s (60 s with `turn_detection: null`) and the next turn continues without lost audio. A turn with less than 300 ms of speech is dropped with no upstream request.

Each turn is wrapped in a WAV header in memory and sent through the batch routing with `response_format=json`, plus `language` when set. One goroutine transcribes the turns in order. At most 8 turns wait; a full queue drops the oldest pending turn with a `failed` event. A failed turn answers `conversation.item.input_audio_transcription.failed`, not `error`.

### OpenWhispr meetings

OpenWhispr sends meeting audio only to realtime WebSocket providers, and the OpenAI Realtime URL is fixed in the app. `scripts/openwhispr-patch.sh` changes that URL in `/opt/OpenWhispr/resources/app.asar` to this router (`127.0.0.1:8330`) and keeps the original as `app.asar.orig`. The script also clears the stuck hover look of the dictation pill when the window hides, and for this it rebuilds the archive header (sizes, offsets, hashes).

```bash
sudo scripts/openwhispr-patch.sh            # apply, then restart OpenWhispr
sudo scripts/openwhispr-patch.sh --restore  # put the original file back
```

In OpenWhispr, set the meeting transcription provider to OpenAI Realtime with your own key. The key can be any text when the router has no client keys; else it must be a router client key. An OpenWhispr update replaces `app.asar` and removes the patches: run the script again. The script applies only the missing patches, and it writes nothing when a target text is not found exactly one time.

## Response formats per provider

| `response_format` | `openai` type | `openai` with `plain_json` | `elevenlabs` type | `azure-speech` type |
| --- | --- | --- | --- | --- |
| `json` | yes | yes | yes | yes |
| `text` | yes | yes | yes | yes |
| `verbose_json` | yes, from the upstream `verbose_json` | refused | yes, built from the words | yes, one segment per phrase, with words |
| `srt`, `vtt` | yes, from the upstream segments | refused | yes, from segments built from the words | yes, one cue per phrase |

For the `openai` type, the router always asks the upstream for `verbose_json` with segment timestamps, and converts it. This gives the audio duration for the usage counters. Set `plain_json: true` on an account whose upstream supports only `json` and `text`. For such an account, a request that needs timestamps skips the account and goes to the next one.

For ElevenLabs, `verbose_json` has `words` with `speaker` (from `speaker_id`) when diarization is on. Segments start a new line at a sentence end, at a silence over 1 second, and at a speaker change. Segments have a `speaker` field too.

## Azure Speech (MAI-Transcribe-2.5)

The `azure-speech` type sends the upload to the Azure Speech fast transcription API with Microsoft's MAI-Transcribe models. You need a Speech (Foundry) resource in a region that offers MAI-Transcribe. Only some Speech regions offer it; see the "Transcribe with MAI-Transcribe" column in the Microsoft Speech service regions list.

```json
"providers": {
  "azure": {
    "type": "azure-speech",
    "base_url": "https://your-resource.cognitiveservices.azure.com",
    "convert": "ffmpeg",
    "accounts": [{ "name": "azure-1", "api_key": "env:AZURE_SPEECH_KEY" }]
  }
},
"models": {
  "mai-transcribe-2.5": [{ "provider": "azure", "model": "MAI-Transcribe-2.5" }]
}
```

`base_url` is the resource endpoint. `api_key` is a resource key. The target `model` is the Azure model name, for example `MAI-Transcribe-2.5` or `MAI-Transcribe-2`.

The request is `POST {base_url}/speechtotext/transcriptions:transcribe?api-version=2025-10-15` with the header `Ocp-Apim-Subscription-Key`. The form has an `audio` part (the file) and a `definition` part (JSON):

| Client field | `definition` |
| --- | --- |
| target `model` | `enhancedMode: {"enabled": true, "model": "..."}` |
| `timestamp_granularities[]=word`, or `verbose_json`, `srt`, `vtt` | `enhancedMode.modelOptions.timestamps: "word"`. Else `"segment"`, which gives the duration for the usage counters. |
| `transcribe_style` | `enhancedMode.modelOptions.transcribeStyle` (`verbatim`, the Azure default, or `clean`). |
| `language` | `locales: ["<language>"]`. Without it, Azure detects the language. |
| `diarize=true` | `diarization: {"enabled": true}` |
| `num_speakers` | `diarization.maxSpeakers`, only with `diarize=true`. Must be a positive integer. |
| `keyterms` (repeated) | `phraseList: {"phrases": [...]}` |
| always | `profanityFilterMode: "None"`, so that the transcript keeps the words as spoken. Azure masks profanity by default. |

`prompt` and `temperature` have no Azure field; the router drops them.

The response maps as follows: `text` is the `combinedPhrases` texts joined with a space. `language` is the locale of the first phrase. `duration` is `durationMilliseconds` (or the end of the last phrase). Each phrase becomes one segment, with `speaker` set to `speaker_<n>` when diarization is on. `words` come from the phrase words, with the phrase speaker.

### Audio formats and `convert`

MAI-Transcribe takes WAV, MP3, and FLAC only. The router finds the format from the first bytes of the upload, not from the file name, and sends the matching file name and content type.

| Group `convert` | WAV, MP3, FLAC | Other formats (Ogg Opus, WebM, M4A, ...) |
| --- | --- | --- |
| absent or `"off"` | sent as they are | the target is skipped with no penalty for its accounts, and the next target gets the upload. With no other target, the answer is 415 `unsupported_media_type`. |
| `"ffmpeg"` | sent as they are; converted when `diarize=true` | converted to 16 kHz mono FLAC |

With `convert: "ffmpeg"`, the router runs `ffmpeg` once per request (once per part of a split WAV), at most 2 minutes, with temp files in the spool directory that it always removes. A client abort stops `ffmpeg`. All accounts of the group get the converted file; other targets get the original bytes. If the conversion fails, the router goes to the next target and does not cool down the account. `ffmpeg` must be on `PATH`: the router checks this at start when a group sets `convert: "ffmpeg"`.

Diarization needs mono audio. The router cannot know the channel count without decoding, so with `convert: "ffmpeg"` and `diarize=true` it also converts WAV, MP3, and FLAC uploads. Without conversion, the upload goes as it is and Azure answers.

Azure errors (`{"error": {"code": "...", "message": "..."}}`) follow the normal rules: 401 and 403 mark the key invalid, 429 cools down (with `Retry-After`), 5xx and 408 back off, and other 4xx go back to the client.

## Chat completions (transcript cleanup)

`POST /v1/chat/completions` sends a chat request to an LLM, for example to clean up a transcript. A client needs only a base URL and a model name. The route uses the same client keys, accounts, cooldowns, request log, and totals as transcription.

In this example config, the model `cleanup` tries two TokenRouter models, then Groq, then Anthropic Claude:

```json
"providers": {
  "tokenrouter": {
    "type": "openai",
    "base_url": "https://api.tokenrouter.com/v1",
    "accounts": [{ "name": "tokenrouter-1", "api_key": "env:TOKENROUTER_API_KEY" }]
  }
},
"models": {
  "cleanup": [
    { "provider": "tokenrouter", "model": "deepseek/deepseek-v4.1-flash-1017-free", "params": { "thinking": { "type": "disabled" } } },
    { "provider": "tokenrouter", "model": "z-ai/glm-5.3-flash-free", "params": { "reasoning_effort": "low" } },
    { "provider": "groq", "model": "openai/gpt-oss-120b", "params": { "reasoning_effort": "low" } },
    { "provider": "anthropic", "model": "claude-opus-5-5", "params": { "output_config": { "effort": "low" } } }
  ]
}
```

Point the client at the router: base URL `http://127.0.0.1:8330/v1`, model `cleanup`, and a client key as the API key (any text when no client keys are set).

```sh
curl http://127.0.0.1:8330/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model": "cleanup", "messages": [{"role": "user", "content": "Fix this text: um so i think we should uh ship it"}]}'
```

Rules:

- Only `openai` and `anthropic` type providers serve chat. The router skips the other targets of the model. A model with no `openai` or `anthropic` target answers 400.
- The body is a JSON object of at most 1 MB (else 413) with a string `model` (else 400). `"stream": true` answers 400, because the router does not stream.
- For each target, the router sets `model` to the target `model`. Then it merges the target `params` over the request, key by key. A key with the value `null` in `params` deletes that key from the request. `params` is valid only for `openai` and `anthropic` targets. The dashboard Models editor shows `params` as JSON for each target.
- The router sends the request to `{base_url}/chat/completions` with the account key as a Bearer token. A 200 response goes back to the client as it is. A 200 that is not JSON counts as a server error.
- One attempt has a fixed timeout of 15 seconds. A timeout, a network error, 5xx, 408, 429, or 402 puts the account in cooldown and goes to the next account, then to the next target. 429 without `Retry-After` uses the normal backoff (30 s, doubling). 401 and 403 mark the account invalid for that model.
- Another 4xx means the provider refuses this request, for example a parameter that it does not know. The router does not try other accounts of the same target, but it goes to the next target, because another provider can accept the request. When no target accepts it, the last upstream 4xx goes back to the client. When every account is cooling down or busy, the answer is 429 with `Retry-After`. With no enabled account, it is 503.
- Each upstream model has its own state for each account: cooldown, counters, and rotation. Groq limits requests per model, so a 429 for `groq-1` and `openai/gpt-oss-20b` does not stop `groq-1` for other models or for transcription. `max_concurrent` counts the requests in flight for one account and one model. The state is in the state file, and Reset and a new key clear it too.
- The dashboard shows a chat model that no account can serve now as a problem.
- The request log marks these requests with `kind` `chat`. The log and the totals never hold the messages.

### Anthropic (Claude)

An `anthropic` provider group sends chat requests to the Anthropic Messages API. It serves chat only: the transcription routes skip its targets, and a model with only `anthropic` targets answers 400 to a transcription.

```json
"anthropic": {
  "type": "anthropic",
  "accounts": [{ "name": "anthropic-1", "api_key": "env:ANTHROPIC_API_KEY" }]
}
```

- `base_url` is optional. The default is `https://api.anthropic.com`. The router sends `POST {base_url}/v1/messages` with the account key in `x-api-key` and the header `anthropic-version: 2026-10-21`.
- The router translates the OpenAI request. It joins all `system` and `developer` messages with a blank line into the Anthropic `system` field. It keeps `user` and `assistant` messages in order. A message content can be a string or a list of `text` parts (joined with a blank line); other part types, such as images, and other roles, such as `tool`, make this target refuse the request (400), so the router goes to the next target.
- `max_tokens` comes from `max_completion_tokens` or `max_tokens`, else it is 16000. `stop` becomes `stop_sequences`. The router drops all other client keys. This includes `temperature`, `top_p`, and `top_k`, because the API answers 400 to them.
- The target `params` merge over the translated body. `claude-opus-5-5` always thinks; `"params": {"output_config": {"effort": "low"}}` makes it cheaper and faster (its default effort is medium). For a cheaper model, set the target `model` to `claude-sonnet-5-5` or `claude-haiku-5-5`.
- The router translates the response to an OpenAI `chat.completion`. It joins the text blocks and ignores the other blocks, for example thinking. `stop_reason` `max_tokens` becomes `finish_reason` `length`; all others become `stop`.
- A response with `stop_reason` `refusal` is not a success. The router goes to the next target, as for another 4xx, and the account gets no cooldown. When no target accepts the request, the client gets 400 with a message that the model refused it.
- 529 (overloaded) is a 5xx, and 402 (billing) is a quota error. See "Routing and cooldowns".
- The dashboard Test button sends `GET {base_url}/v1/models?limit=1` for an `anthropic` account. It uses no tokens.

## Configuration

The config is one JSON file. Default path: `$XDG_CONFIG_HOME/stt-router/config.json`, else `~/.config/stt-router/config.json` (on macOS and Windows, the OS config directory). The state file is `$XDG_STATE_HOME/stt-router/state.json`, else `~/.local/state/stt-router/state.json`.

Flags:

| Flag | Description |
| --- | --- |
| `-config PATH` | Config file path. |
| `-listen HOST:PORT` | Overrides `listen` from the config. |
| `-version` | Print the version and exit. |

Top-level keys:

| Key | Default | Description |
| --- | --- | --- |
| `listen` | `127.0.0.1:8330` | Listen address. |
| `management_key` | generated | Key for the dashboard and `/api/`. `env:NAME` is allowed. |
| `client_keys` | `[]` | `[{"name": "...", "key": "..."}]`. `env:NAME` is allowed for `key`. |
| `keyless_loopback` | `false` | Clients on this computer (peer address `127.0.0.1` or `::1`) need no key, also when `client_keys` is set. A key that does not match counts as no key, because some local clients always send one (OpenWhispr sends its OpenAI key). |
| `state_file` | see above | Path of the state file. |
| `max_upload_mb` | `1024` | Biggest upload. |
| `spool_memory_mb` | `8` | Uploads up to this size stay in memory; bigger ones go to a temp file. |
| `request_timeout` | `"10m"` | Total time for one upstream attempt (Go duration). |
| `quota_cooldown` | `"1h"` | Cooldown after a quota error. |
| `request_log_size` | `500` | Entries in the request log. |
| `frame_ancestors` | `[]` | Origins that can show the dashboard in an `<iframe>`, for example `["http://127.0.0.1:8790"]`. Each value is `http` or `https`, a host, and an optional port, with no path and no wildcard. Empty means no page can frame it. |
| `providers` | | Map from group name to a provider group. |
| `models` | | Map from client model name to a list of targets. |

Provider group:

| Key | Description |
| --- | --- |
| `type` | `openai`, `elevenlabs`, `azure-speech`, or `anthropic` (chat only). |
| `base_url` | For `openai`, the URL before `/audio/transcriptions` and `/chat/completions`, for example `https://api.groq.com/openai/v1` or `https://api.openai.com/v1`. For `elevenlabs`, `https://api.elevenlabs.io` (the default). For `azure-speech`, the resource endpoint, for example `https://your-resource.cognitiveservices.azure.com`. For `anthropic`, `https://api.anthropic.com` (the default). |
| `convert` | `azure-speech` only. `"off"` (the default) or `"ffmpeg"`. See "Audio formats and `convert`". |
| `accounts` | List of accounts. |

Account:

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Unique in the group. No `/`. |
| `api_key` | | The provider key, or `env:NAME`. |
| `enabled` | `true` | Disabled accounts are never used. |
| `weight` | `1` | An account with weight 2 gets twice the requests of an account with weight 1. |
| `max_concurrent` | `0` (no limit) | Requests in flight on this account. For chat completions: on this account and one upstream model. |
| `max_file_mb` | `0` (no limit) | Skip this account for bigger uploads. Use `25` for the Groq free tier. The smallest value in the first target of a model also sets where long WAV uploads are split. |
| `plain_json` | `false` | The upstream supports only `json` and `text`. |

Target: `{"provider": "<group name>", "model": "<upstream model>"}`, with an optional `"params": {...}`. `params` is a JSON object for chat completions. It is valid only for `openai` and `anthropic` providers. See "Chat completions".

The router validates the config at start and lists every problem it finds. Unknown keys are errors, so a typo does not go unnoticed.

The router reads the config file only at start. The dashboard writes its changes to the file atomically with mode 0600. If you edit the file by hand, stop the router first, because a later change from the dashboard writes the whole file again.

## Routing and cooldowns

For a request, the router tries the targets of the model in order. For each target it tries the accounts of the group, one at a time, until one succeeds. It never sends the same upload to two accounts at the same time.

An account is usable when it is enabled, not in cooldown, under `max_concurrent`, and the upload is not over its `max_file_mb`. Among usable accounts, the router takes the least recently used one, adjusted by `weight`.

| Upstream result | Action |
| --- | --- |
| 2xx | Success. The backoff counters of the account go back to zero. |
| 429 | Cooldown until the `Retry-After` time (seconds or HTTP date), else the time in a "try again in 1m2.5s" text in the body, else backoff: 30 s, doubling, up to 1 h. Try the next account. |
| 401, 403 | The account is marked `invalid` for 24 h. Try the next account. Use "Reset" in the dashboard after you fix the key. Changing the key also clears it. |
| 402, or ElevenLabs `quota_exceeded` | Cooldown `quota_cooldown` (1 h). Try the next account. |
| 5xx, 408, timeout, network error | Backoff: 5 s, doubling, up to 5 min. Try the next account. |
| 413 (transcription) | The file is too big for this account, as with `max_file_mb`. No cooldown. Try the next account, then the next target. |
| other 4xx | Return the error to the client at once. No cooldown, no retry. (A chat completion goes to the next target first.) |

When no account of any target is usable, the answer is 429 with `Retry-After` set to the soonest cooldown end.

The router writes cooldowns, counters, totals, and the request log to the state file. It writes at most every 2 seconds, atomically, and once more at shutdown. On SIGINT or SIGTERM it stops accepting requests, waits up to 60 seconds for requests in flight, and flushes the state.

## Dashboard

Open `http://127.0.0.1:8330/` and sign in with the management key. The key stays in the browser tab; close the tab to sign out. The page uses one dark theme and self-hosted Inter fonts (`internal/server/inter-*.woff2`, SIL Open Font License, see `internal/server/inter-OFL.txt`).

The page has three daily views and one setup group:

- **Problems** (the home view). The heading is one sentence, for example "Speech works. mai-transcribe-2.5 is down. Cleanup works." Below it is one row for each problem that needs you: an invalid key, a model that no step can serve now, or a model whose clients got errors in the last hour with no fallback. Each row says what happened, what clients get, and has at most one fix, for example Replace key, Add fallback step, or Reset cooldown. "See failed requests" opens the Log for that model. A cooldown that ends by itself while another account serves is not a problem. "Now serving" shows the account that serves each lane (Speech for `auto`, Cleanup for `cleanup`). When a refresh fails, the heading says "The router does not answer." and the page hides the fix buttons and "Now serving" until the router answers again.
- **Chains**. Each model and its steps, top to bottom. Move a step with the up and down buttons, remove it, or add a step. Each change is saved to the config at once. If the save fails, the old order comes back.
- **Log**. The recent requests, with All, Failed and Retried filters and a search box. Open a row to see each attempt.
- **Setup**: Accounts (Add provider with STT and LLM presets, filter by STT or LLM, Edit/Delete provider, plus Reset when cooling, Test, Edit, Disable or Enable, and Delete in the Edit dialog for each account) and Client keys. The base URL and a copy button are at the bottom of the sidebar.

The page refreshes every 5 seconds while the tab is visible and no dialog is open.

The "Test" button sends a 0.5 second silent WAV to one account, also when the account is in cooldown. A success clears the cooldown; a failure applies the rules above. For an `anthropic` account it lists one model instead, and the result does not change the cooldowns of its chat models (use Reset for those).

## Management API

The dashboard uses these endpoints. They need `Authorization: Bearer <management key>`. No response contains a full provider key or client key; keys are masked to the last 4 characters (`...ab12`), and a key shorter than 12 characters to `****`.

| Method and path | Description |
| --- | --- |
| `GET /api/status` | Totals, provider groups with account states and the `next` account, the chat states (`chat`, and `chat_next` for the next account of each chat model), models, client keys. |
| `GET /api/logs` | The request log. |
| `POST /api/providers` | Add a provider group (`name`, `type`, `base_url`, optional `convert`, optional first `account`). |
| `PUT /api/providers/{group}` | Change a provider group (including rename, which updates model targets). |
| `DELETE /api/providers/{group}` | Delete a provider group that no model references. |
| `POST /api/providers/{group}/accounts` | Add an account. |
| `PUT /api/providers/{group}/accounts/{name}` | Change an account. Omitted fields keep their values; an empty `api_key` keeps the key. |
| `DELETE /api/providers/{group}/accounts/{name}` | Delete an account. |
| `POST /api/providers/{group}/accounts/{name}/reset` | Clear the cooldown and the invalid mark, also of the chat states of the account. |
| `POST /api/providers/{group}/accounts/{name}/test` | Send the test WAV (an `anthropic` account: `GET /v1/models?limit=1`). Optional body `{"model": "..."}`. |
| `PUT /api/models/{name}` | Create or replace a model: `{"targets": [...]}`. |
| `DELETE /api/models/{name}` | Delete a model. |
| `POST /api/client-keys` | Add a client key: `{"name": "...", "key": "..."}`. Without `key`, the router generates one and returns it once. |
| `DELETE /api/client-keys/{name}` | Delete a client key. |

## Security notes

- On a loopback address (`127.0.0.1`, `::1`, `localhost`) with no client keys, clients need no key. On any other address the router refuses to start unless the config has client keys and a management key.
- With `keyless_loopback`, requests from a loopback peer address need no key, so local programs keep working when the router listens on `0.0.0.0`. The router checks only the TCP peer address, not `X-Forwarded-For`. Do not use this option behind a reverse proxy on the same computer: then every request comes from loopback.
- Keys are compared in constant time.
- The router never logs keys, audio, or chat messages. The request log stores the client key name, not the key.
- If an upstream error text contains the account key, the router masks it before it stores or returns the text.
- The config and state files are written with mode 0600, in a directory with mode 0700.
- The dashboard is one embedded page with no external requests, served with a strict Content Security Policy. The management key is kept in `sessionStorage` of the browser tab.
- By default no page can show the dashboard in a frame. Each origin in `frame_ancestors` can frame it. That origin can then show the dashboard inside its own page, so list only origins that you trust. The framed dashboard still needs the management key.
- The router speaks plain HTTP. To expose it on a network, put a TLS reverse proxy in front of it.

## Performance

The router reads the upload once into a spool: memory up to `spool_memory_mb`, then a temp file. It streams the multipart body to the upstream from the spool, with a known length, for each attempt. When the `Content-Length` shows that the upload is bigger than `spool_memory_mb`, it goes straight to the temp file. Each account has its own HTTP transport with keep-alive and HTTP/2 (chat completions share one per provider group), so parallel parts of a split upload on two accounts do not share one connection, and one stalled connection cannot fail all parts. No lock is held during an upstream call. The temp file is removed after the request, also when the client aborts.

The benchmark in `internal/server/bench_test.go` posts a multipart upload with `response_format=srt` to a fake upstream on loopback, once directly and once through the router. Medians of 3 runs with `make bench` (`-benchtime 3s`), Go 1.25, Intel Core i9-12900KF, Linux, in Docker:

| Upload | Direct to fake upstream | Through the router | Router allocations |
| --- | --- | --- | --- |
| 64 KB | 0.12 ms | 0.48 ms | 250 KB, 402 allocs |
| 1 MB | 0.53 ms | 2.35 ms | 1.25 MB, 407 allocs |
| 16 MB | 9.7 ms | 44.5 ms | 0.44 MB, 412 allocs (8.9 MB before 0.7.0) |

The router overhead is a few tenths of a millisecond plus one extra copy of the upload over loopback, and a temp file write above 8 MB. A real transcription takes seconds, so the overhead is small. The numbers changed by about 2x between runs on this busy desktop; run `make bench` on your own machine.

## Limits

- Transcription, and chat completions for transcript cleanup. There is no `/v1/audio/translations` and no streaming responses (`"stream": true` answers 400). The realtime endpoint is turn-based: it is not a token stream.
- Only PCM WAV uploads are split. A large compressed upload (Ogg, MP3, MP4) goes whole, so it needs an account without a file size limit.
- The router stores the whole upload before it sends the first byte upstream. This adds the upload time to the latency, and it is what makes retries on other accounts possible.
- One process owns the state. Do not run two routers on the same state file.
- Changes to `listen`, timeouts, and limits need a restart. The dashboard edits providers, accounts, models, and client keys only.
- An upstream response over 64 MB is treated as an error.
- ElevenLabs segments come from a simple rule (sentence end, 1 s silence, speaker change), not from the provider.
- The OpenAI type passes `prompt`; ElevenLabs and Azure Speech have no prompt field, so the router drops it there.
- MAI-Transcribe-2.5 is a preview model. The router sends WAV, MP3, and FLAC to it as they are and needs `convert` for other formats. Diarization needs mono audio. The model is offered only in some Speech regions.
- Latency in the dashboard is in whole milliseconds.

## License

MIT. See `LICENSE`.
