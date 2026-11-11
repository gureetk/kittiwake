<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/logo/kittiwake-lockup-dark.svg">
    <img alt="Kittiwake" src="docs/logo/kittiwake-lockup-light.svg" height="96">
  </picture>
</p>

<p align="center">An IMAP to JMAP bridge with push, no Google required.</p>

> [!WARNING]
> Kittiwake is in early development. Nothing described here is usable yet. This README describes what is being built, and the [roadmap](#roadmap) shows what exists.

## What it is

Kittiwake is a small self-hosted service that watches an ordinary IMAP mailbox and gets new mail onto your phone without the phone holding a connection open.

Most hosted mail providers speak IMAP, not JMAP, and IMAP's only way to push is a connection the phone keeps alive around the clock. Kittiwake holds that connection on a machine you already run, and reaches the phone through [UnifiedPush](https://unifiedpush.org/) instead. Your provider stays the source of truth; Kittiwake stores no mail of its own.

It offers three modes. Each can be switched on per account, and they can run together.

| Mode | What it does | What the phone needs |
| --- | --- | --- |
| **Wake** | Sends an empty signal when mail arrives, so a mail app syncs on its own | A mail app that accepts a wake address, such as [Sterna Mail](https://zff.dev/emon/sterna-mail) |
| **Notify** | Posts a notification to an [ntfy](https://ntfy.sh/) topic, with as much or as little detail as you choose | The ntfy app |
| **JMAP** | Presents the mailbox as a JMAP server with standard encrypted push | Any JMAP client that supports UnifiedPush |

Wake and Notify are small and make no changes to your mailbox. JMAP mode is the larger part: it lets a JMAP client read, organise and send mail through a provider that only offers IMAP and SMTP.

## How it works

```mermaid
flowchart LR
    provider["Mail provider<br/>IMAP and SMTP"]
    subgraph kittiwake["Kittiwake"]
        watcher["IMAP watcher"]
        sender["Push sender"]
        store["Index store"]
        api["JMAP API"]
    end
    distributor["UnifiedPush distributor<br/>such as ntfy"]
    phone["Phone"]

    provider -- new mail --> watcher
    watcher --> sender
    sender -- push --> distributor
    distributor --> phone
    phone <-- JMAP --> api
    api --- store
    api <-- IMAP and SMTP --> provider
```

- The **IMAP watcher** holds one IDLE connection per watched folder and reconnects when it drops.
- The **push sender** delivers a wake signal, a notification or an encrypted JMAP state change, and only to hosts you have allowed.
- The **index store** and **JMAP API** exist only in JMAP mode. They translate between JMAP and the provider's IMAP and SMTP.

Wake and Notify need only the first two parts, and open no listening port.

## Design principles

- **Small.** One static binary, one config file, one SQLite file. No web interface.
- **Closed by default.** Wake and Notify are outbound only. JMAP mode is meant for a private network, behind your own reverse proxy, never the open internet.
- **Your mailbox password stays put.** Clients sign in to Kittiwake with their own per-device credential, which can be revoked without touching the mailbox.
- **Nothing leaks through push.** A wake signal carries no content. JMAP pushes are encrypted to the app ([RFC 8291](https://www.rfc-editor.org/rfc/rfc8291)). Notification content is off until you turn it on.
- **Standards first.** JMAP mode follows [RFC 8620](https://www.rfc-editor.org/rfc/rfc8620) and [RFC 8621](https://www.rfc-editor.org/rfc/rfc8621), so it is not tied to one mail app.
- **Optional extras stay optional.** Features that depend on the provider, such as Sieve filters or contacts, sit behind config switches and are off by default.

## Roadmap

- [ ] **1. Core watcher.** Config loading, IMAP login, IDLE with keepalive and reconnect.
- [ ] **2. Wake mode.** Push sender with a host allowlist; wake signals.
- [ ] **3. Notify mode.** ntfy notifications with three levels of detail.
- [ ] **4. JMAP: read.** Session, folders, message lists and bodies, attachments.
- [ ] **5. JMAP: sync and push.** Incremental changes, encrypted push subscriptions, EventSource.
- [ ] **6. JMAP: write.** Flags, moves, deletes, drafts, folder management.
- [ ] **7. JMAP: send.** Submission through the provider's SMTP, identities, Sent copies.
- [ ] **8. Extras and hardening.** Provider-dependent features and a conformance test run.

Planned after that: several accounts under one instance, sign-in through an OpenID Connect provider, and VAPID for push services that require it.

## Configuration

Configuration will be a single TOML file. This is a sketch of the intended shape and will change before the first release.

```toml
[push]
# Hosts Kittiwake may post to. Anything else is refused.
allowed_hosts = ["ntfy.example.org"]

[[account]]
name = "personal"
imap = "imap.example.org:993"
smtp = "smtp.example.org:465"
username = "me@example.org"
password_file = "/etc/kittiwake/personal.pass"
watch = ["INBOX"]

  [account.wake]
  enabled = true
  url_file = "/etc/kittiwake/personal.wake-url"

  [account.notify]
  enabled = false
  url = "https://ntfy.example.org/mail"
  content = "none"        # none | sender | sender+subject

  [account.jmap]
  enabled = false
  listen = "192.0.2.10:8080"
  public_url = "https://kittiwake.example.org"
```

Secrets are read from files or environment variables, never written in the config itself.

## Security

Kittiwake holds the credentials for your mailbox, and in JMAP mode all of your mail passes through it. Treat the machine it runs on as you would the mailbox itself.

- Run it in its own container or virtual machine, with outbound access limited to your mail provider and your push server.
- Use an app-specific password for the mailbox where your provider offers one.
- A wake address is a secret. Anyone who has it can make your phone check for mail, though they cannot read anything.
- Do not expose JMAP mode to the internet.

## Non-goals

- Kittiwake is not a mail server. It never receives mail from the internet.
- It is not a hosted or multi-tenant service. It serves the accounts in its config file.
- It does not provide calendars or file storage.

## The name

A kittiwake is a small seabird, a relative of the terns, and its name happens to end in "wake".

## Licence

Kittiwake will be released under the [GNU Affero General Public License v3.0](https://www.gnu.org/licenses/agpl-3.0.html). The licence file is added with the first code.
