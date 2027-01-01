# German Trainer — AI-powered German conversation practice via phone

For the AGI conversation-profile interface and the production recording
boundary, see [docs/profiles.md](docs/profiles.md). The live 555 route and
deployment are managed by Ansible.

Asterisk AGI application for practicing spoken German through phone calls.

```
User calls → Asterisk AGI → STT (own recognition servers/Groq/polza/openrouter, per STT_ENGINE) → LLM (OpenAI/polza/openrouter/Claude CLI/Codex CLI) → TTS (own Higgs server/polza/openrouter/OpenAI/ElevenLabs/Piper/Yandex) → audio back to user
```

## Prerequisites

Russian psychological support is available as a separate `psychologist`
profile on extension **777** in the production Ansible dialplan. It allows
caller utterances up to seven minutes, uses independent model settings, and
sends a recognized transcript with brief written advice plus the call recording.
See [conversation profiles](docs/profiles.md) and
[profile configuration](profiles/psychologist.env.example). Extension **333** is
the same psychologist in German ([`psychologist_de`](profiles/psychologist_de.env.example)).
Extension 555 keeps the existing German tutor behavior.

- Ubuntu server with Asterisk 13+
- Go 1.18+
- [Codex CLI](https://developers.openai.com/codex/cli) or [Claude Code CLI](https://docs.anthropic.com/en/docs/claude-code) installed and authenticated as `sergey` when using the respective CLI engine
- ffmpeg
- [Task](https://taskfile.dev) runner
- [Piper TTS](https://github.com/rhasspy/piper) (optional, for local TTS)

## Project structure

```
cmd/german_trainer/main.go    — entrypoint: config check, dependencies, signals
cmd/german_trainer/conversation.go — the call: turns, playback outcomes, report
cmd/send_recording/main.go    — posts a finished call recording to the webhook
internal/
  config/config.go            — .env loader (strict values)
  agi/channel.go              — Asterisk AGI protocol
  httpx/httpx.go              — shared HTTP rules: no redirects, bounded reads
  slots/slots.go              — request limit shared by all calls (lock files)
  proc/proc.go                — helper programs under the call's context
  diaglog/writer.go           — allow-list log filter for private profiles
  stt/
    stt.go                    — STT interface and factory
    custom.go                 — our own two recognition servers: failover, retries
    recording.go              — WAV reader, cuts at pauses, 8→16 kHz
    groq.go                   — Speech-to-Text via Groq Whisper API
    polza.go                  — Speech-to-Text via polza.ai
    openrouter.go             — Speech-to-Text via openrouter.ai
  tts/
    tts.go                    — TTS interface, factory and the style filter
    voice.go                  — per-call voice: playable pieces, fallback engine
    custom.go                 — own Higgs TTS server: call sessions, NDJSON stream
    resample.go               — 24→8 kHz low-pass decimator for streamed PCM
    style.go                  — expression-tag dialect per TTS model
    openai.go                 — OpenAI cloud TTS
    elevenlabs.go             — ElevenLabs cloud TTS
    piper.go                  — Piper local TTS
    polza.go                  — polza.ai cloud TTS
    openrouter.go             — openrouter.ai cloud TTS
  llm/
    llm.go                    — LLM interface, Spec and factory
    openai_compat.go          — shared OpenAI-compatible chat client
    openai.go                 — dialog via the OpenAI API
    polza.go                  — LLM via polza.ai
    openrouter.go             — LLM via openrouter.ai
    claude.go                 — LLM via Claude CLI
    codex.go                  — LLM via Codex CLI (GPT-6 Luna)
  session/session.go          — call session: private directory, history, cleanup
  skill/skill.go              — skill file frontmatter parser
deploy/german_trainer_agi     — AGI wrapper (no setuid; drops Asterisk's RT priority)
asterisk/extensions_german.conf — example dialplan for a manual install
skill.md                      — German tutor personality prompt
```

## Setup

### 1. Clone and configure

```bash
git clone <repo-url> /root/german-trainer
cd /root/german-trainer
task install   # creates /etc/german-trainer/.env from .env.example (root:asterisk 0640)
```

`task install` never overwrites an existing `.env`. Edit
`/etc/german-trainer/.env` with your API keys:

```
GROQ_API_KEY=gsk_your_key_here
ELEVENLABS_API_KEY=sk_your_key_here
ELEVENLABS_VOICE_ID=EXAVITQu4vr4xnSDxMaL
ELEVENLABS_MODEL=eleven_flash_v2_5
OPENAI_TTS_API_KEY=sk-your_openai_key_here
OPENAI_TTS_MODEL=tts-1
OPENAI_TTS_VOICE=nova
TTS_ENGINE=openai
CLAUDE_MODEL=sonnet
PIPER_MODEL=/usr/local/share/piper-voices/de_DE-kerstin-low.onnx
SKILL_FILE=/etc/german-trainer/SKILL.md
CLAUDE_BIN=/usr/local/bin/claude
HISTORY_DIR=/var/lib/german-trainer
```

The AGI runs as the Asterisk user with no privilege elevation, so every path
in the `.env` must be readable by it — nothing under `/root`. `HISTORY_DIR`
only hosts the per-call private directories (0700, removed at the end of the
call); `task install` creates `/var/lib/german-trainer` for it, owned by
`asterisk`. Numbers and booleans are parsed strictly: a malformed value stops
the call before `ANSWER` and is named by `german_trainer --check-profile`.

### 2. Install Piper voice (optional, for local TTS)

```bash
mkdir -p /usr/local/share/piper-voices
pip3 install piper-tts
# Download German female voice
wget -O /usr/local/share/piper-voices/de_DE-kerstin-low.onnx \
  "https://huggingface.co/rhasspy/piper-voices/resolve/main/de/de_DE/kerstin/low/de_DE-kerstin-low.onnx"
wget -O /usr/local/share/piper-voices/de_DE-kerstin-low.onnx.json \
  "https://huggingface.co/rhasspy/piper-voices/resolve/main/de/de_DE/kerstin/low/de_DE-kerstin-low.onnx.json"
```

### 3. Prompts and themes

`task install` (step 1, and again on every `task deploy`) copies `SKILL.md`
and `summary_skill.md` to `/etc/german-trainer/` (root:asterisk 0640), adds
`themes.txt` there if it is missing, and creates the `HISTORY_DIR` above. Once
the `.env` is edited, check a profile as the call will see it:

```bash
sudo -u asterisk /var/lib/asterisk/agi-bin/german_trainer --check-profile german
```

### 4. Build and deploy

This is the manual, local installation. Production is deployed from the
infrastructure repository instead, see
[Production routing and recording](docs/profiles.md#production-routing-and-recording).

```bash
task test      # optional: vet + race-enabled test suite
task deploy    # build, install (no setuid), reload the dialplan
```

The AGI directory is `/var/lib/asterisk/agi-bin`, the layout of Asterisk built
from source. Asterisk from the Ubuntu packages reads
`/usr/share/asterisk/agi-bin`: pass it as
`task deploy AGI_DIR=/usr/share/asterisk/agi-bin` and use it in the commands of
this file. `asterisk -rx "core show settings"` prints the right one.

`task install` copies `german_trainer`, `send_recording` and the
`deploy/german_trainer_agi` wrapper to the AGI directory, owned by root, group
`asterisk`, mode 0750. The program runs as the Asterisk user, exactly as in
production; nothing is installed setuid.

**Upgrading a manual install made with the old setuid wrapper.** The old
dialplan called `AGI(german_trainer_wrapper)`, a setuid-root binary. `task
install` now puts the unprivileged `german_trainer_agi` script under that name
too, so calls keep working through the upgrade, but the program then runs as
the Asterisk user. Before switching:

- move every path the old `.env` points into `/root` (prompts, Piper voice,
  `CLAUDE_BIN`, `HISTORY_DIR`) to a place the Asterisk user can read;
- run `sudo -u asterisk /var/lib/asterisk/agi-bin/german_trainer --check-profile german`
  (and the same for every ID in `PROFILE_IDS`);
- change the dialplan to `AGI(german_trainer_agi)` and drop `Answer()` before
  it (see step 5). The `german_trainer_wrapper` copy can be removed after that.

### 5. Configure Asterisk dialplan

Add to your `/etc/asterisk/extensions.conf` (the full example, with an
optional recording subroutine, is `asterisk/extensions_german.conf`):

```ini
[german-training]
exten => 555,1,Set(AGISIGHUP=no)
 same => n,AGI(german_trainer_agi)
 same => n,Hangup()
```

There is no `Answer()` before the AGI: the program answers the call itself,
once the configuration and the call's providers are ready, so a call that
cannot work rings out instead of being answered into silence. `AGISIGHUP=no` keeps the process alive after the hangup so the post-call
report is delivered; the app detects the hangup from the next AGI reply and by
probing the channel between the stages of a turn. If you record calls with
MixMonitor, build the file name from `${UNIQUEID}`, never from caller data such
as `${CALLERID(number)}`: the name ends up in the command MixMonitor runs.

Include the context in your outbound dial context:

```ini
[call-out]
include => german-training
```

Reload: `asterisk -rx "dialplan reload"`

### 6. Call extension 555

Dial `555` from a SIP phone connected to Asterisk. Music plays while the AI generates and voices a greeting, then conversation begins.

## Task commands

| Command | Description |
|---|---|
| `task build` | Compile `german_trainer` and `send_recording` |
| `task test` | `go vet` and the race-enabled test suite |
| `task install` | Build + deploy to Asterisk AGI directory |
| `task deploy` | Build + deploy + reload Asterisk dialplan |
| `task logs` | Tail the AGI log |
| `task clean` | Remove build artifacts |
| `task reload` | Reload Asterisk dialplan |

## Switching STT engine

Edit `STT_ENGINE` in `/etc/german-trainer/.env`:

| Value | Engine | Notes |
|---|---|---|
| `groq` | Groq Whisper | `whisper-large-v3`. Requires `GROQ_API_KEY` |
| `polza` | polza.ai | OpenAI-compatible. Model via `POLZA_STT_MODEL`, key `POLZA_API_KEY` |
| `openrouter` | openrouter.ai | OpenAI-compatible. Model via `OPENROUTER_STT_MODEL`, key `OPENROUTER_API_KEY` |
| `custom` | Our own two recognition servers | The production engine for German. Addresses, key, language and limits come from the config — see below |

### Our own recognition servers (`custom`)

Two equal servers that are updated one at a time, so the client knows both:

```bash
STT_ENGINE=custom
CUSTOM_STT_URLS=https://stt1.praxisconcierge.de,https://stt2.praxisconcierge.de
# One key for both servers. The synthesis key is a different one.
CUSTOM_STT_TOKEN=...
# "auto": the field is not sent.
CUSTOM_STT_LANGUAGE=de
# Seconds for one recording, every retry included.
CUSTOM_STT_TIMEOUT=30
# Requests at once across all calls.
CUSTOM_STT_MAX_PARALLEL=4

# Answers when both servers fail. Empty disables the fallback.
STT_FALLBACK_ENGINE=openrouter
# Seconds; caps whichever engine is the fallback.
STT_FALLBACK_TIMEOUT=20
```

The servers admit callers by IPv4 address. A `no connection, is this machine's
IPv4 address on the server's allow-list?` in the log usually means just that.

A recording is converted to 16 kHz and cut at pauses into parts of up to 30
seconds. A 5xx, a broken connection or a timeout goes to the other server at
once; after both failed the client pauses and tries again, three rounds at most.
A 4xx is final. When the servers do not answer, the recording goes to
`STT_FALLBACK_ENGINE`, and the log says so:

```
Custom STT took 482ms for 2.1s of audio (parts: 1)
WARN Custom STT server 1 failed (custom stt HTTP 503), round 1 of 3
WARN Custom STT failed (custom stt HTTP 503), falling back to OpenRouter
OpenRouter STT answered instead of Custom
```

An **empty** transcript is not a failure — it is how the servers report "no
speech" — so it is returned as is and the fallback is never asked to invent
words out of silence. A reply *without* a `text` field (or one that is not JSON
at all) counts as a failure and does go to the fallback.

The servers recognise German (`CUSTOM_STT_LANGUAGE=de`) and Russian (`ru`,
checked on both on 2026-12-29). Before the fix of that day they translated
Russian speech into German, so test a Russian phrase after a server update.

An unrecognised `STT_ENGINE` or `STT_FALLBACK_ENGINE` is refused at startup
(and by `--check-profile`) instead of quietly resolving to Groq, so a typo
cannot redirect the audio. The same holds for TTS and LLM engine names.

## Switching TTS engine

Edit `TTS_ENGINE` in `/etc/german-trainer/.env`:

| Value | Engine | Notes |
|---|---|---|
| `openai` | OpenAI TTS | Voices: `nova` (female), `alloy`, `shimmer`, `echo` (male), `fable`, `onyx` (male, deep). Models: `tts-1` (fast), `tts-1-hd` (quality) |
| `elevenlabs` | ElevenLabs | Realistic voices. Free tier: 10 min/month |
| `piper` | Piper (local) | Free, no API needed, runs offline. Requires piper-tts + voice model |
| `polza` | polza.ai | OpenAI-compatible. Model via `POLZA_TTS_MODEL`, voice `POLZA_TTS_VOICE`, key `POLZA_API_KEY` |
| `openrouter` | openrouter.ai | OpenAI-compatible. Model via `OPENROUTER_TTS_MODEL`, voice `OPENROUTER_TTS_VOICE`, key `OPENROUTER_API_KEY` |
| `custom` | own Higgs server | Streams PCM; playback starts after ~1s. `CUSTOM_TTS_URL`, `CUSTOM_TTS_TOKEN`, `CUSTOM_TTS_VOICE` (`female`/`male`); `CUSTOM_TTS_MAX_PARALLEL`; `TTS_FALLBACK_ENGINE` takes over when it fails |
| `yandex` | Yandex SpeechKit v3 | REST gateway of the gRPC API; `YANDEX_TOKEN`, `YANDEX_TTS_MODEL`, `YANDEX_TTS_VOICE`, `YANDEX_TTS_ROLE` |

For Russian psychologist calls on 777, configure its independent profile:

```dotenv
TTS_ENGINE=yandex
YANDEX_TOKEN=your_yandex_api_key_here
YANDEX_AUTH_TYPE=auto
YANDEX_TTS_MODEL=livetts
YANDEX_TTS_VOICE=sofia
YANDEX_TTS_ROLE=casual
TTS_STYLE_TAGS=auto
```

Production values belong in `vault_german_trainer_psychologist_env` in the
Ansible vault. The base trainer profile on 555 keeps its own engine and models.
`YANDEX_AUTH_TYPE=auto` uses `Api-Key` for API keys and `Bearer` for `t1.` IAM
tokens; `api-key` and `iam` explicitly select the scheme. User/federated IAM
tokens also require `YANDEX_FOLDER_ID` and expire, so they must be refreshed.
Service-account API keys do not need a folder header.

The [v3 REST API](https://aistudio.yandex.ru/ru/docs/speechkit/tts/api/tts-v3-rest)
uses the same synthesis model and settings as gRPC. All audio chunks are joined
before conversion to private 8kHz mono WAV files for Asterisk. Text-only LiveTTS
messages are ignored; malformed or failed streams never play partial audio.
Long replies use `unsafeMode` to allow automatic splitting into utterances;
Yandex bills each utterance separately.

### Expression tags

The tutor writes the emotion into its own reply — `[laugh]`, `<whisper>…</whisper>`,
`[sarcastically]` — and the voice plays the tag instead of reading it. Each vendor
spells the markup differently, so the dialect is resolved from the TTS model id and
its vocabulary is appended to the tutor system prompt at startup:

| Model id contains | Dialect | Markup |
|---|---|---|
| `grok` + `tts` | grok | 12 inline sounds (`[laugh]`, `[sigh]`, `[pause]`, …) plus 12 wrapping styles (`<whisper>…</whisper>`, `<slow>`, `<angry>`, …) |
| `gemini` + `tts` | gemini | any descriptive word in square brackets (`[sarcastically]`, `[giggles]`, `[very fast]`) |
| ElevenLabs `v3` | elevenlabs | audio tags in square brackets (`[laughs]`, `[whispers]`, `[sarcastic]`) |
| `TTS_ENGINE=custom` | higgs | closed list of `<\|category:name\|>` tags: emotions and styles at the start of a sentence, `<\|sfx:laughter\|>Haha,` sounds and `<\|prosody:pause\|>` inline; no `long_pause` |
| `TTS_ENGINE=yandex` | yandex | native pauses `<[tiny]>` through `<[huge]>`, `sil<[300]>`; word accent `<[accented]>` / `**word**`; vowel stress `зам+ок` |
| anything else | off | none — the model is told to write plain text |

`TTS_STYLE_TAGS` overrides the detection: `auto` (default), `off`, or a dialect name.
Whatever the dialect, every reply is filtered before synthesis: markup the engine
does not know is removed rather than spoken out loud, and the history file — the
input to the post-call analysis — is always stored without tags.

Yandex's [native markup](https://aistudio.yandex.ru/ru/docs/speechkit/tts/markup/tts-markup)
is separate from the request-wide voice role. Sofia LiveTTS supports `casual`
and `support`; other voices have their own role vocabulary. Grok/Gemini emotion
tags and SSML are removed. Phoneme substitutions are excluded from the dialog
guide so ordinary words remain available to the written transcript. Disabling
markup with `TTS_STYLE_TAGS=off` leaves the configured voice role active.

Example — switch to OpenAI with a different voice:
```bash
# Edit /etc/german-trainer/.env
TTS_ENGINE=openai
OPENAI_TTS_VOICE=shimmer

# No rebuild needed, just update the env file
```

Example — switch to ElevenLabs:
```bash
TTS_ENGINE=elevenlabs
```

Example — switch to local Piper:
```bash
TTS_ENGINE=piper
```

Example — switch STT and TTS to OpenRouter:
```bash
STT_ENGINE=openrouter
TTS_ENGINE=openrouter
OPENROUTER_API_KEY=sk-or-...
```

## Switching LLM engine

Edit `LLM_ENGINE` in `/etc/german-trainer/.env`:

| Value | Engine | Notes |
|---|---|---|
| `polza` | polza.ai | OpenAI-compatible chat. Model via `LLM_MODEL` / `LLM_SUMMARY_MODEL`, key `POLZA_API_KEY`. Default `openai/gpt-5.4-mini` (dialog) |
| `openrouter` | openrouter.ai | OpenAI-compatible chat. Same model keys, key `OPENROUTER_API_KEY`. Default `mistralai/mistral-medium-3-5` |
| `claude` | Claude Code CLI | Runs the local CLI as a subprocess. Uses `CLAUDE_MODEL` and **ignores** `LLM_MODEL` / `LLM_SUMMARY_MODEL` |
| `codex` | Codex CLI | Uses `LLM_MODEL` / `LLM_SUMMARY_MODEL` (default `gpt-6-luna`) and each task's `REASONING` |
| `openai` | OpenAI Chat Completions | Dialog only. Set `LLM_DIALOG_ENGINE=openai` and supply `OPENAI_API_KEY`; default model `gpt-6-luna`. |

The dialog and the post-call report pick their engine independently:
`LLM_DIALOG_ENGINE` and `LLM_SUMMARY_ENGINE` override `LLM_ENGINE` when set.

To use OpenAI credits for the live conversation, create a project key on the
[OpenAI API keys page](https://platform.openai.com/api-keys). In production,
edit the existing `vault_german_trainer_env` mapping in the infrastructure
repository's `ansible/inventory/group_vars/all/vault.yml` with `ansible-vault edit`.
Set these entries, keeping the existing baseline and report settings:

```yaml
  OPENAI_API_KEY: "<your OpenAI project key>"
  LLM_DIALOG_ENGINE: "openai"
  LLM_MODEL: "gpt-6-luna"
  LLM_DIALOG_REASONING: "high"
  LLM_DIALOG_TEMPERATURE: ""
```

Deploy the updated application and vault together with the `german_trainer`
Ansible role. It renders these entries into `/etc/german-trainer/.env`.
`OPENAI_TTS_API_KEY` is a separate setting for speech synthesis.

To use GPT-6 Luna for both conversation and reports:

```bash
LLM_ENGINE=codex
LLM_DIALOG_ENGINE=codex
LLM_SUMMARY_ENGINE=codex
LLM_MODEL=gpt-6-luna
LLM_SUMMARY_MODEL=gpt-6-luna
LLM_DIALOG_REASONING=low
LLM_SUMMARY_REASONING=medium
CODEX_BIN=/usr/local/bin/codex
CODEX_RUNNER=/usr/local/libexec/german-trainer-codex
```

In production these settings belong in `vault_german_trainer_env` in the
Ansible repository. The `german_trainer` role provides the Codex entrypoint
and a validated sudoers rule for `asterisk` to run its timeout wrapper as `sergey`. Authenticate
Codex as `sergey` first (`codex login`, then `codex login status`).

Codex runs in `exec` mode with user config ignored, no shell or web tools,
and ephemeral sessions. The application sends prompts and role-preserving
messages through stdin and reads only the final reply of a completed turn
from JSON events. The dialog deadline is 20 seconds; the report deadline is
10 minutes. HTTP report providers retain their 180-second per-attempt deadline.
Failure or empty dialog output reaches the existing spoken fallback.
Codex uses the CLI's output limit and has no application-level retry or model
fallback; `TEMPERATURE`, `MAX_TOKENS` and `RETRIES` apply to HTTP providers.

Example — fast HTTP model on the call, Claude CLI for the report:
```bash
# Baseline: the report inherits this.
LLM_ENGINE=claude
# The live conversation only.
LLM_DIALOG_ENGINE=openrouter
LLM_MODEL=mistralai/mistral-medium-3-5
# Must stay empty, see below.
LLM_DIALOG_REASONING=
```

Latency is the binding constraint for the dialog: a turn already costs the
caller STT plus TTS time, so the LLM has roughly a second to spare. Reasoning
models spend several seconds "thinking" before the first word and are a poor
fit — measured against `SKILL.md`, `~x-ai/grok-latest` averaged 15s per turn
and `google/gemini-3.7-flash` 4s (its thinking cannot be switched off), while
`mistralai/mistral-medium-3-5` answered in 0.7s. Note that non-reasoning models
often *accept* `LLM_DIALOG_REASONING` and turn thinking on: that one field takes
mistral-medium-3-5 from 0.7s to 6.2s. Leave it empty unless the model needs it.

## How it works

1. **Call starts** → Asterisk runs the AGI through `german_trainer_agi` (as the Asterisk user); the configuration is checked before `ANSWER`
2. **Greeting** → music plays while the LLM generates a German greeting and TTS synthesizes it, then the audio plays
3. **Listen** → records user speech (up to 2.5 min, stops after 5s silence)
4. **Transcribe** → sends audio to the engine chosen by `STT_ENGINE` (our own recognition servers in production), with `STT_FALLBACK_ENGINE` behind it
5. **Respond** → music plays through transcription, LLM response and TTS synthesis, then the audio plays
6. **Repeat** → up to 25 turns per call
7. **End** → caller hangup, the turn limit or a terminal failure triggers cleanup (history + temp files deleted). Goodbye phrases are ordinary dialog input and never trigger a hangup.
8. **Failures** → a reply that cannot be synthesized or played is replaced by a fixed spoken line, never by silence; three failures in a row end the call with an apology, and when both voices fail the call ends after the optional `FAILURE_SOUND`.
