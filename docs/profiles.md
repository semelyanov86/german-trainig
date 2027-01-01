# Conversation profiles

The AGI accepts zero or one positional argument. No argument (and the explicit
ID `german`) selects the existing German trainer. A named profile must appear
in `PROFILE_IDS` in `/etc/german-trainer/.env`; its settings are read only from
`/etc/german-trainer/profiles/<id>.env`. IDs contain only lowercase ASCII
letters, digits, `_` and `-`, start with a letter, and have at most 32
characters. An unknown ID, extra argument, missing file or incomplete profile
ends the AGI before it answers. An AGI argument never becomes a file path.

The base `.env` still supplies provider credentials, shared endpoints, and
defaults. The named file can override any existing model, engine, voice,
timeout, retry, and prompt-path key. No migration is needed for 555. A named
profile must explicitly set its scenario fields so it cannot inherit the
German prompt, themes, report recipient, or custom STT language by accident.
The profile's prompt must exist and contain text when the call starts.

Minimum named profile file, using generic example text rather than a proposed
support persona:

```dotenv
LANGUAGE=ru
SKILL_FILE=/etc/german-trainer/support_skill.md
GREETING_PROMPT=Начни разговор и поприветствуй собеседника.
SILENCE_PROMPT=Попроси собеседника сказать что-нибудь.
SILENCE_LINE=Я вас не слышу. Скажите, пожалуйста, что-нибудь.
GLITCH_LINE=Извините, возникла техническая ошибка. Повторите, пожалуйста.
OUTAGE_LINE=Извините, сервис сейчас недоступен. Позвоните позже.
HISTORY_ROLE=Ассистент
SUMMARY_ENABLED=false
LOG_UTTERANCES=false
STT_LANGUAGE=ru
CUSTOM_STT_LANGUAGE=ru
LLM_MODEL=provider/model-for-this-profile
OPENROUTER_TTS_VOICE=voice-for-this-profile
```

`LANGUAGE=de|ru` selects the transcript script guard, LLM history wrapper,
and TTS expression-tag guide. `STT_LANGUAGE` controls Groq, polza and
OpenRouter; it defaults to `LANGUAGE`. `CUSTOM_STT_LANGUAGE` separately
controls the custom engine and also defaults to `STT_LANGUAGE` for a named
profile. `auto` omits the language field. The custom engine recognises German
and Russian, so the field must match the language of the profile.
The German profile retains its old `CUSTOM_STT_LANGUAGE` value and defaults to
`de` when absent. For a themed
profile, set both `THEMES_FILE` and `THEME_PROMPT` with `{theme}` at the desired
insertion point. Without a themes file, `GREETING_PROMPT` is used directly.
The silence, glitch and outage lines are fixed spoken fallbacks.
Caller text, including goodbye phrases, is always ordinary dialog input and
never triggers a hangup. The caller ends the call; the existing turn limit and
failure guards still apply. Legacy `FAREWELL_PHRASES`, `FAREWELL_LINE` and
`FAREWELL_MODE` settings are ignored and can be removed from existing configs.

`MAX_RECORD_SECONDS` limits one caller utterance (2–900 seconds); its default
remains 150 for the trainer. A value of 1 was accepted before but could never
yield a turn (an utterance needs 1.2s of speech) and is now refused. Silence of five seconds or `#` ends it earlier.
`GREETING_NOTICE`, when set, is prepended verbatim
to the generated greeting, providing a caller notice independently of the LLM.

`SUMMARY_ENABLED=false` skips report model creation, report generation and
webhook delivery. It is the default for named profiles; the German default is
true. If enabled, set `SUMMARY_SKILL_FILE` for the report's system prompt,
`SUMMARY_PREFIX` for the instruction preceding the transcript, and
`NOTIFY_WEBHOOK_URL` plus `NOTIFY_WEBHOOK_TOKEN` if the report should be sent.
Named profiles do not inherit the German report prompt or recipient. An empty
webhook URL generates a report but does not send or save it. `LOG_UTTERANCES`
defaults to false for named profiles: the shared text log then retains only
fixed diagnostic categories, failure kinds and HTTP status codes, with no utterances, raw
provider responses, request URLs or CLI stderr. Per-call history files have
mode `0600` and are removed after the call. The German logging default remains
true.

The log file is `LOG_FILE` (default `/tmp/german_trainer.log`, the old fixed
path). It is opened with mode `0600` and without following a symlink; an
existing file is narrowed to `0600` on the next call, so it must be owned by
the service user. Read it as that user (`task logs` uses
`sudo -u asterisk`). With utterances logged (the German default) the log holds
caller speech: consider `LOG_UTTERANCES=false` there too, or point `LOG_FILE`
at a directory with a retention policy. No webhook URL is ever logged.

`FAILURE_SOUND` names an optional prerecorded Asterisk sound (letters, digits,
`_`, `-`, `+`, `/`; no extension) played when neither the primary nor the
fallback voice can speak; the call then ends with reason `tts_failed`, also
when another failure led to that closing line. It is reset for named profiles,
like the other spoken lines.

All values are parsed strictly. A number that is malformed, negative where it
cannot be, overflowing or outside its range (`*_RETRIES` 0–10, token limits
0–1,000,000, timeouts 0–600 seconds) and a boolean other than lowercase
`true`/`false` stop the call before `ANSWER`; the value itself is never
printed. `TRUE`, `True` or `False` used to read as false and are refused now
rather than turning `LOG_UTTERANCES` or `SUMMARY_ENABLED` on. Such a value
fails the loading of the configuration itself, before the log of the profile
is known: the call writes `ERROR configuration, the call was not answered:
<key> …` to the default log (`/tmp/german_trainer.log`) and no `Call ended`
event. A configuration that loads but does not hold together (an unknown
engine, a missing prompt) is logged as `config_error` in the profile's log.
`german_trainer --check-profile <id>` reports both kinds.
`0` keeps its old meaning ("use the default") wherever it had one. An unknown
engine name — STT, STT fallback, TTS, TTS fallback, style tags, LLM dialog or
summary — is refused the same way instead of silently selecting another
provider. Run `--check-profile` after every vault change.

The log also retains `Call started`, `Call turn` and `Call ended` events for
every profile, including private ones. They contain the numeric Asterisk
`uniqueid` for CDR correlation, turn number, final stage, fixed exit reason,
duration and numeric AGI status/result. `hangup_requested=true` means the app
is about to issue its own hangup; `disconnect=asterisk_hangup`, `dead_channel`,
`channel_down` (a probe found the channel in a state other than Up),
`input_eof`, `input_error`, `write_error`, `reply_hangup` (a reply labelled
`(hangup)`), `protocol_error` (a reply without an AGI status),
`reply_timeout` (no reply within the command's deadline), `signal_hangup`
(SIGHUP) or `terminated` (SIGTERM/SIGINT) describes the observed AGI closure.
Exit reasons include `agi_error`, `config_error`, `answer_failed`,
`record_errors`, `stt_errors`, `history_errors`, `tts_errors` (the third
failure in a row was the voice's; the outage line was spoken) and `tts_failed`
(the voice could not say even a fixed line) besides the earlier ones. A report that was generated but not delivered is logged as
`Summary: report not delivered` for every profile.
This does not identify who sent a SIP BYE or its network cause. Exit events
are written before final-recording transcription and post-call report work,
so that their timestamp reflects the observed end of the conversation.
The events contain no caller number, command paths, utterances, raw replies,
URLs or provider error bodies.

`SUMMARY_MODE=transcript_advice` generates only the written advice with the
report model and inserts the saved transcript verbatim in the delivered report.
The German `analysis` format and its report-size diagnostic remain unchanged.
If advice generation fails, the transcript is delivered with an explicit
technical-error note. Temporary audio and history of every call live in a
random 0700 session directory under `HISTORY_DIR` (or the system temp
directory when it is empty), removed after report delivery; `HISTORY_DIR`
must be writable by the service user. TTS uses this same directory,
including partial output. Production cleans abandoned directories after 12h.
The transcript/advice mode records replies after successful playback, includes
spoken technical fallbacks, and transcribes a usable final recording after
hangup — only in this mode: an `analysis` report or a profile without a report
never transcribes the final recording. The transcript is recognized speech;
interrupted assistant playback cannot be represented as a reliable complete
utterance.

## Production routing and recording

Production is Asterisk 24 built from source in the systemd-nspawn container
`phone` on `phone.itvolga.com`, since 2026-12-29. The source of truth is the
Ansible roles under `/data/server/ansible` (`playbooks/13-phone.yml` with
`inventory/phone.yml`), not `task deploy` or this repository's dialplan example.
The Asterisk on the previous server is stopped and kept only for a rollback: do
not deploy there. From `/data/server`:

```bash
task phone:trainer                                             # published main
task phone:trainer -- -e german_trainer_force_rebuild=true     # rebuild the same commit
task phone:trainer -- -e german_trainer_local_src=<worktree>   # unpublished tree
```

A deployment that installs new binaries restarts Asterisk and drops every call in
progress: check `asterisk -rx "core show channels"` in the container first. The
binaries and the wrappers are in `/var/lib/asterisk/agi-bin`, the configuration
in `/etc/german-trainer`, the checkout in `/opt/german-trainer`, the recordings
in `/var/spool/asterisk/monitor`.

The current 555 route
in `roles/asterisk/templates/extensions.conf.j2` calls
`AGI(german_trainer_agi)` without an argument and calls `GoSub(sub-monitor,s,1)`.
That subroutine starts `MixMonitor` and runs `send_recording_wrapper.sh` when
recording ends. AGI profile settings cannot disable that separate audio path.
Leave 555 as it is. On another extension, pass a literal ID such as
`AGI(german_trainer_agi,support)` and decide whether that route invokes
`sub-monitor`. Omitting it disables both full-call recording and its audio
webhook; a record-without-send policy needs a distinct dialplan subroutine.
Do not alter the shared `sub-monitor`, which serves other calls. Preserve
`AGISIGHUP=no` on a route that needs a post-hangup report. The Ansible AGI
wrapper already forwards arguments to the Go binary.

With `AGISIGHUP=no` the app detects a hangup from the next AGI reply and probes
the channel (`CHANNEL STATUS`) after STT, after the model and before playback,
and after a failed request as well, so no new request starts (not even the
spoken glitch line). A stage that is already running finishes, together with
its own retries and fallback provider: with the shipped settings that is up to
30+20 seconds of STT on 555 and 60+60 seconds on 777.
`AGISIGHUP=yes` is also supported: the SIGHUP then cancels the request in
flight, a reply Asterisk still owes (a `RECORD FILE`) gets 5 more seconds,
and the report still runs. Switching it is an Ansible change to verify
on a test call first.

A recording subroutine such as `sub-monitor` (Ansible, not this repository)
should build its file name from `${FILTER(0-9.,${UNIQUEID})}`: the name becomes
part of the command MixMonitor runs at the end of the recording, so caller
data such as `${CALLERID(number)}` does not belong in it, or only through
`FILTER(0-9+,…)`. `send_recording` itself requires one absolute path,
converts into a private temporary directory, refuses redirects and never
prints the webhook URL.

For another profile, update the Ansible vault-rendered `.env` with
`PROFILE_IDS`, deploy the named profile file and its prompt files with
appropriate ownership and permissions from `roles/german_trainer`, and add
the new extension in `roles/asterisk`. Choose and review the report recipient,
recording/send policy, provider data flow, transcript retention and caller
notice before routing any calls. Crisis handling belongs after STT and the
silence/noise guard, before the ordinary LLM turn in
`cmd/german_trainer/main.go`; its escalation rules and human/emergency
handoff need a separate design before a support profile goes live.
The Claude CLI backend passes the conversation through stdin, like Codex, so
caller speech no longer appears in the process list; only the profile's fixed
system prompt is still an argument (`--system-prompt`).

## Psychologist on 777

`profiles/psychologist.env.example` defines the Russian scenario.
`psychologist_skill.md` asks for a lively conversation rather than a fixed
"name the feeling, then ask a question" loop, which callers heard as robotic.
Each reply picks what fits the moment: a direct answer, an opinion, a short
reaction, a factual follow-up, a story or a reflected feeling. Feelings are
named only when the caller talks about experiences and the guess adds
something; a question is optional. An explicit request for an opinion or
advice is answered directly, and advice is given unasked where it helps
(owner's decision, 2026-12-29). The persona is a cynical "bratan" (a blunt male buddy), with minimal
friendliness, dark humour, slang and uncensored swearing; it mocks the
situation, never pain, and stops when the caller asks. Advice may also come as
a short, possibly invented story about "someone who called before"; the AI never
claims clinical practice, and admits the story is a composite if asked. Direct
imminent danger overrides all of this: no swearing, jokes, cynicism or stories
there. The opening uses informal Russian and identifies the
AI. It does not announce recording or the written report. The dialogue does
not volunteer those technical details; it answers honestly if asked directly.

`psychologist_summary_skill.md` generates only concise written suggestions;
the application copies the complete recognized transcript directly. Emotional
TTS tags remain enabled, and markup is removed from history.
One caller utterance can last seven minutes; the call still has at most 25 turns.

Production settings are independent in
`vault_german_trainer_psychologist_env`, rendered to
`/etc/german-trainer/profiles/psychologist.env`. Engines, dialog/report models
and STT remain independently configurable. STT uses our own recognition servers
(`STT_ENGINE=custom`, `CUSTOM_STT_LANGUAGE=ru`). Psychologist
TTS uses our own Higgs server (`TTS_ENGINE=custom`, `CUSTOM_TTS_VOICE=male`),
whose URL and token are inherited from the base `.env`; Russian text is read
fine with its only declared language, `de-DE`. `TTS_FALLBACK_ENGINE=elevenlabs`
keeps ElevenLabs `eleven_v3_conversational`, voice Callum
(`N2lVS1w4EtoT3dr4eOWO`, male), as the voice of a call the server cannot take or
fails in. `TTS_STYLE_TAGS=auto`
enables the Higgs `<|category:name|>` tags and their Russian guide; tags reach
synthesis and are removed from the transcript. The prompt uses masculine first-person forms.
Profile changes do not alter 555. The profile
explicitly configures the same report recipient. 777 uses the existing MixMonitor/audio delivery subroutine,
as requested. Deploy profile assets first, then the narrowly tagged
`asterisk_dialplan` task in Ansible. The default 555 route has no profile argument.
Before exposing 777, Ansible runs `german_trainer --check-profile psychologist`:
this read-only command validates settings and prompt availability without
answering or calling providers. A missing/old binary or incomplete profile
prevents activation of the new dialplan.

## The same psychologist in German on 333

Profile `psychologist_de` is the psychologist of 777 in German: same persona,
safety rules, models, male voice, seven-minute utterances, recording and report
recipient. Only the language, the prompt (`psychologist_de_skill.md`) and the
spoken lines differ; `profiles/psychologist_de.env.example` lists them and
`TestGermanPsychologistDiffersOnlyInLanguage` keeps the two examples in step.
A change of persona or safety rules belongs in both prompts.

- The prompt is written in German rather than translated word for word: Russian
  swearing and slang do not survive translation. It is not a language lesson, so
  the caller's German is neither corrected nor praised.
- The German voice guides (`internal/tts/style.go`) were written for the tutor of
  555 and mention "your question at the end"; the prompt says that this applies
  only to a reply that asks one.
- The report goes to the owner and stays Russian: the German transcript verbatim,
  then short Russian advice from `psychologist_summary_skill.md`, shared with 777.

In production Ansible derives the profile from
`vault_german_trainer_psychologist_env` and overrides the lines above
(`german_trainer_psychologist_de_overrides` in `inventory/group_vars/all/vars.yml`),
so a new model or voice on 777 reaches 333 as well. `psychologist_de` must be in
`PROFILE_IDS` of the base `.env`.

Prompt design references: [WHO psychological first aid](https://www.who.int/publications/i/item/9789241548205)
and [NIMH support in immediate danger](https://www.nimh.nih.gov/health/publications/5-action-steps-to-help-someone-having-thoughts-of-suicide).
