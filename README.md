# bottled-signal-client

A Signal messenger client as an OpenHost app. [signal-cli](https://github.com/AsamK/signal-cli) runs inside the
container, either as the **primary device** for a phone number (your phone can then be linked to it as a secondary
device) or as a **linked device** of the account on your phone, like Signal Desktop. A web chat UI sits on top. Message
history from a phone's on-device backup can be imported, and (as a primary) exported back as one.

## using it

The login page offers two ways in. **Register** makes this server the number's primary device: it holds the account,
and your phone becomes a device linked to it. **Link** makes this server a device linked to your phone, which stays the
primary. Linking is simpler and keeps the phone in charge; registering means the server keeps working if the phone is
lost or offline for weeks, at the cost of the phone no longer being the primary.

### as the primary device

1. **Register.** Open the app and choose *Register a phone number*: it asks for the number and whether to send the
   code by text or call, then for a captcha if Signal wants one (solve it at
   [signalcaptchas.org](https://signalcaptchas.org/registration/generate.html) and copy the *Open Signal* link), then the
   code, and the Signal PIN if the number has registration lock. Registering signs out whatever phone was the primary
   for that number.
2. **Set a profile name and PIN** in settings (⚙). The PIN turns on registration lock, which you want for a number
   whose primary lives on a server.
3. **Link your phone.** On the phone, choose to link to an existing account so it shows a QR code. In settings ›
   *Linked devices*, scan it with a camera, upload a screenshot, or paste the `sgnl://linkdevice?…` link. The phone gets
   contacts and groups, and everything from then on. A device that offers to transfer message history while linking
   (Signal Desktop, iPads, phones linked as a second device) also gets the history stored here, with its attachments:
   they're uploaded newest first for up to 20 minutes (Signal rate-limits uploads), and older ones show as unavailable.
4. **Import history.** On the phone, make an on-device backup (Settings › Chats › Backups), zip the `SignalBackups`
   folder, and in settings › *Import history from a backup* upload the zip with the 64-character recovery key. The zip
   goes up in 8MB chunks and an interrupted upload continues where it stopped. Importing is idempotent: messages are
   identified by author and sent timestamp, as Signal identifies them, so re-importing or overlapping with live
   messages doesn't duplicate anything.
5. **Move history to a phone (optional).** Settings › *Move history to a phone* builds an on-device backup of
   everything here, zipped, plus the account's recovery key. Unzip it onto a phone and restore it during Signal's setup.
   This moves the account back to the phone: the phone becomes the primary device and this server is signed out (the
   phone re-registers the number). Update notices and messages disappearing within a day are left out, as Signal's
   backup rules require; text styles and mentions go as plain text.

### as a linked device

1. **Link.** Open the app and choose *Link to your phone*. On the phone, open Signal › Settings › Linked devices ›
   *Link new device* and scan the QR code (a new one is shown every two minutes until it's scanned). The server gets
   contacts and groups, and everything from then on.
2. **Transfer history.** When the phone offers to transfer your message history, accept. The phone uploads the
   attachments, then an archive of the history; the server waits for it (settings show how far it's got), downloads it
   and imports it. What the phone's transfer leaves out (Signal's apps send recent history, and the attachments they
   had time to upload) can be brought in by importing a backup, as for a primary (step 4 above).

Settings here only have what a linked device can do: the profile name, the history transfer's progress, and
importing. The PIN and linked devices are
managed on the phone, and *Move history to a phone* isn't offered, as the phone has it all already. Unlinking the server
on the phone signs it out.

*Log out* (settings) disconnects the bridge from the account but leaves signal-cli registered (or linked), so nothing
changes for your contacts; *Use the account already on this server* picks it back up.

## how it works

The app is built on [bottled-bridge-core](https://github.com/cloud-in-a-bottle/bottled-bridge-core), shared with the
Messenger, WhatsApp and Instagram apps: a [mautrix bridgev2](https://pkg.go.dev/maunium.net/go/mautrix/bridgev2)
bridge whose "Matrix" side is a local message store, with the web UI and the
[messaging service](https://github.com/cloud-in-a-bottle/messaging-service-spec) on top; see its README. Unlike the
other apps, whose network connector is one of mautrix's, this one has its own, around signal-cli, because mautrix-signal
can only be a linked device; signal-cli can be either. What's here:

- `internal/signalcli/`: runs `signal-cli daemon` (multi-account mode, so registering works before there's an account;
  `--receive-mode on-connection`, so messages stay queued on Signal's servers while the bridge isn't listening), and
  talks to its HTTP JSON-RPC API and event stream. Registering goes through the CLI, as the native build couldn't read
  the JSON-RPC `register` parameters before 0.14.10.
- signal-cli itself is [cloud-in-a-bottle's fork](https://github.com/cloud-in-a-bottle/signal-cli) (see its
  `FORK.md`), built by its CI: upstream's release, plus advertising link and sync when linking, with `finishLink`
  returning the key the phone sends for the history it transfers.
- `internal/connector/`: the bridgev2 network connector. Its login flows are registering, linking (signal-cli's
  `startLink`/`finishLink`, with the link shown as a QR code), and *existing*, which takes over an account signal-cli
  already has. Which device signal-cli is (1 is the primary) is read from its account file at login, and kept with the
  login, so the app can leave out what only a primary can do. A link that came with a history key hands it to
  `internal/history`. Incoming envelopes become the bridge's remote events, and
  what the UI does becomes signal-cli calls. IDs follow mautrix-signal: people by ACI, chats by the other person's ACI
  or the group ID, messages by author and sent timestamp (an edited message takes its latest edit's).
- `internal/msgconv/`: Signal message content (text with mentions and styles, attachments, stickers, quotes, ...)
  as the bridge's message parts, shared by live messages and both importers, so a message is stored the same way
  however it arrives.
- `internal/backup/`: Signal's local backup format (the one shared by iOS/Android/Desktop since 8.30): key derivation,
  decryption and encryption, reading a zip, and writing a `SignalBackups` folder. The `.proto` schemas come from
  [libsignal](https://github.com/signalapp/libsignal) (AGPL-3.0) at a pinned commit, with their Go bindings in
  `backuppb/`; `just protos` updates them (bump the commit and checksums in `scripts/gen_protos.sh`).
- `internal/importer/`: imports a backup through the core's import API (`bridge.Service.ImportMessages`), which
  stores messages as if they had arrived live (so later reactions, replies and edits from Signal find them).
- `internal/exporter/`: writes the store (`store.Store.Export*`) as a backup a phone can restore. It needs the
  account's recovery key, profile key and group master keys, which signal-cli keeps but doesn't expose over JSON-RPC;
  `internal/signalcli/secrets.go` reads them from its storage.
- `internal/linking/`: links devices. One that can take history is linked here rather than by signal-cli, which can't
  send the key Signal's "link and sync" needs: it's sent the account's keys (from signal-cli's storage) and a new key,
  then an archive of the history (the exporter's backup frames, encrypted with that key) and the attachments in it, on
  Signal's CDN. `internal/signalserver/` is the part of Signal's API that takes: provisioning, uploads, the device's
  transfer archive.
- `internal/history/`: receives the history a phone transfers when it links this server: waits for the phone to upload
  the archive (`GET /v1/devices/transfer_archive`, as signal-cli's device), downloads it, and imports it through the
  importer, with its attachments from Signal's CDN.
- `internal/account/`: settings for the account itself (profile name, PIN, linked devices, decoding a device link's QR
  code from a picture).
- `internal/legacy/`: brings over the history of the Python version of this app, which kept its own tables in the
  `main` database: on startup they're renamed out of the store's way, the bridge logs in to the account signal-cli
  still has, and the history is imported (then the old tables are dropped). Attachment files were already where the
  store keeps them.
- `internal/static/`: the settings sections (account, import, export) the core's UI loads, and the icons.

Data: signal-cli's keys and state are in `$OPENHOST_APP_DATA_DIR/signal-cli` (losing them means registering again),
attachments in `$OPENHOST_APP_DATA_DIR/attachments`. The `main` database is the message history itself, the only copy
of it; the `bridge` database is the bridge's bookkeeping. Uploads in flight, exports and files being sent are in the
temp dir.

Message lifecycle rules follow Signal's: disappearing messages are deleted when their timer runs out (and already
expired ones are skipped on import), "delete for everyone" leaves a placeholder with the content removed, view-once
media is removed once viewed, and edits keep their history.

## limitations

- Linked devices get the history as it's stored here, so what the exporter leaves out (update notices, text styles
  and mentions) they don't get either. Their attachments are on Signal's CDN, which keeps files for a few weeks: one the
  device hasn't downloaded by then is gone from it (the copy here stays).
- A transfer that doesn't arrive, or was interrupted (the key to decrypt it is only kept in memory, so a restart while
  waiting loses it), can't be resumed: import a backup from the phone instead.
- A linked device that doesn't connect for about a month is unlinked by Signal.
- Legacy Android `.backup` files (30-digit passphrase) aren't imported; use an on-device backup instead.
- Cloud (Signal-hosted) backups can't be imported; they need Signal's servers to decrypt.
- Not handled: sending stickers, polls (shown as text), payments, stories, calls (no calling at all; call events from
  backups show as updates), sending mentions or text styles (the UI sends plain text).

## development

The app is Go; Python is only used for the container tests.

```bash
just setup   # go deps, the test harness, pre-commit hooks, and the playwright chromium browser
just run     # run locally on http://localhost:8080 with its data in ./dev-data (needs SIGNAL_CLI_BIN)
just test    # Go tests, then the container tests
just check   # gofmt, go vet, ruff
```

Go builds need `-tags sqlite_fts5` (FTS5 for search); the justfile sets `GOFLAGS` for that. Running outside a container
needs `SIGNAL_CLI_BIN`: a signal-cli native binary, from the fork's
[releases](https://github.com/cloud-in-a-bottle/signal-cli/releases).

The Go tests run the real core (bridge, store) and this app's connector against a fake signal-cli daemon
(`internal/signaltest`): incoming envelopes, sending, receipts, edits, reactions, attachments, groups, view-once media,
backup imports (from backups the tests write with `internal/backup`), exports (read back, and imported again into a
fresh server), and the migration from the Python version's database. `tests/test_app.py` uses the OpenHost test
harness and needs podman.

To change the core alongside this app, check out bottled-bridge-core next to it and use a `go.work`
(`go work init . ../bottled-bridge-core`, not committed), push the core, then `just update-core <commit>`.

## license

AGPL-3.0, as it links mautrix (AGPL-3.0) and includes libsignal's backup protos (AGPL-3.0).
