<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/logo/kittiwake-lockup-dark.svg">
    <img alt="Kittiwake" src="docs/logo/kittiwake-lockup-light.svg" height="96">
  </picture>
</p>

<p align="center">An IMAP to JMAP bridge with push, no Google required.</p>

> [!WARNING]
> Kittiwake is in early development. So far it can watch a mailbox, log the mail that arrives, send wake signals to a mail app, post notifications to ntfy, and serve the mailbox to a JMAP app, with push, where the app can mark, move and delete messages, save drafts, manage folders and send mail. This README describes what is being built, and the [roadmap](#roadmap) shows what exists.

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

- [x] **1. Core watcher.** Config loading, IMAP login, IDLE with keepalive and reconnect.
- [x] **2. Wake mode.** Push sender with a host allowlist; wake signals.
- [x] **3. Notify mode.** ntfy notifications with three levels of detail.
- [x] **4. JMAP: read.** Session, folders, message lists and bodies, attachments.
- [x] **5. JMAP: sync and push.** Incremental changes, encrypted push subscriptions, EventSource.
- [x] **6. JMAP: write.** Flags, moves, deletes, drafts, folder management.
- [x] **7. JMAP: send.** Submission through the provider's SMTP, identities, Sent copies.
- [ ] **8. Extras and hardening.** Search snippets, quotas, mailbox queries and push for every type are done, as is an example service unit. A run of the JMAP conformance tests against a live server, and extras such as vacation responses, Sieve filters and contacts, are still to come.

Planned after that: several accounts under one instance, sign-in through an OpenID Connect provider, and VAPID for push services that require it.

## Trying it

Kittiwake logs in to your mailbox, waits for mail, and writes a log line for each new message. On its own it opens folders read-only and changes nothing in the mailbox. With Wake mode switched on, it also tells your mail app to check for mail, with Notify mode switched on, it posts a notification for the ntfy app to show, and in JMAP mode it serves the mailbox to a JMAP mail app, which can then change and send mail.

You need [Go](https://go.dev/dl/) 1.26 or newer.

```sh
git clone https://github.com/gureetk/kittiwake.git
cd kittiwake
go build ./cmd/kittiwake
cp kittiwake.example.toml kittiwake.toml
```

In `kittiwake.toml`, fill in your mail server and username, and set `password_file = "personal.pass"`. Then create that file next to it, readable only by you, and put the mailbox password in it, alone on one line:

```sh
touch personal.pass && chmod 600 personal.pass
```

Start it, and stop it again with Ctrl-C:

```sh
./kittiwake -config kittiwake.toml
```

It reports the connection and then each new message, by number only. Timestamps are left out here:

```text
level=INFO msg="kittiwake started" version=… folders=1
level=INFO msg=watching account=personal folder=INBOX messages=42 capabilities="IDLE IMAP4rev1 ..."
level=INFO msg="new mail" account=personal folder=INBOX count=1 first_uid=4321 last_uid=4321
```

To run it as a service, [`contrib/kittiwake.service`](contrib/kittiwake.service) is an example systemd unit that gives Kittiwake its own user, a private state directory for the index, and nothing else it does not need.

Logs name accounts, folders and message numbers, and never contain mail content, addresses or passwords. `-log-level debug` adds more detail, including a server's own wording when it turns a request down, which is the one place text from outside Kittiwake appears.

### Wake mode

Wake mode needs a mail app that can hand out an address to be woken through. [Sterna Mail](https://zff.dev/emon/sterna-mail) offers one for IMAP accounts and calls it a relay push address. The address comes from the UnifiedPush app on your phone, such as ntfy.

1. In the mail app, ask for the address and copy it. Treat it as a secret: anyone who has it can make your phone check for mail.
2. Put it in a file next to `kittiwake.toml`, alone on one line and readable only by you:

   ```sh
   touch personal.wake-url && chmod 600 personal.wake-url
   ```

3. In `kittiwake.toml`, list the host of that address under `[push]`, and switch the mode on for the account:

   ```toml
   [push]
   allowed_hosts = ["ntfy.example.org"]

   [[account]]
   # name, imap, username and password_file as before

     [account.wake]
     url_file = "personal.wake-url"
   ```

Kittiwake then posts a signal to that address when it starts watching, and whenever mail arrives:

```text
level=INFO msg="wake signals on" account=personal
level=INFO msg="new mail" account=personal folder=INBOX count=1 first_uid=4322 last_uid=4322
level=INFO msg="wake signal sent" account=personal
```

A signal says nothing about the mail: no sender, no subject, not even a count. Mail that arrives in a burst gets one signal, and signals are kept at least ten seconds apart so that the app can finish one check before the next. If the app gives you a new address, put it in the file; Kittiwake reads the file before every signal, so there is nothing to restart.

### Notify mode

Notify mode needs an [ntfy](https://ntfy.sh/) server and the ntfy app on your phone. It suits a mail app that cannot be woken, or no mail app at all. The notifications are Kittiwake's own and appear under the ntfy app.

1. In the ntfy app, subscribe to a topic on your server. Unless the server limits who may subscribe, pick a name that cannot be guessed, because anyone who knows it can read what is posted there.
2. Put the address of the topic, such as `https://ntfy.example.org/mail-personal`, in a file next to `kittiwake.toml`, alone on one line and readable only by you:

   ```sh
   touch personal.ntfy-url && chmod 600 personal.ntfy-url
   ```

   If the server wants a login before it lets anyone publish, create an [access token](https://docs.ntfy.sh/config/#access-tokens) there and put it in a second file in the same way.

3. In `kittiwake.toml`, list the server under `[push]`, and switch the mode on for the account:

   ```toml
   [push]
   allowed_hosts = ["ntfy.example.org"]

   [[account]]
   # name, imap, username and password_file as before

     [account.notify]
     url_file = "personal.ntfy-url"
     # token_file = "personal.ntfy-token"
     content = "none"
   ```

`content` decides how much of a message a notification shows:

| `content` | Title | Text |
| --- | --- | --- |
| `"none"`, the default | New mail | 1 new message |
| `"sender"` | Alice Example | New mail |
| `"sender+subject"` | Alice Example | Lunch on Friday? |

```text
level=INFO msg="notifications on" account=personal content=none
level=INFO msg="new mail" account=personal folder=INBOX count=1 first_uid=4323 last_uid=4323
level=INFO msg="notification sent" account=personal messages=1
```

At `"none"`, mail that arrives together gets one notification that gives the number. At the other two levels each message gets a notification of its own, unless more than five arrive together, which get a single one that says how many there are. So does a message whose sender and subject are not known. Kittiwake does not announce mail that arrived while it was not running.

The default says only that mail has arrived, and there is a reason for that. Whatever a notification shows is sent to the push server, kept there for a while so that a phone that was offline still gets it (ntfy keeps messages for 12 hours unless set otherwise), and shown on your lock screen. At `"none"`, Kittiwake does not read anything of a message. At the other two levels it asks the mail server for a summary of each new message's header, which is where the sender and the subject come from, and never for its text.

A few more things to know:

- A sender's name is whatever the sender wrote. As in any mail app, it is not proof of who sent the message.
- Names and subjects are shown in whatever character set they were written in. One in a set Kittiwake does not know is left out, and the notification falls back to the sender's address or to "New mail".
- Kittiwake asks the push server not to pass a notification on to Google's Firebase. A server you run yourself only does that if you have set it up to. On ntfy.sh, which does, the ntfy app from Google Play then shows notifications late unless instant delivery is switched on in the app. The app from F-Droid always delivers that way.
- With Wake mode on as well, a mail app that shows notifications of its own will give you two for each message.

### JMAP mode

JMAP mode serves the mailbox to a JMAP mail app, such as [Sterna Mail](https://zff.dev/emon/sterna-mail) with a JMAP account. The app can read folders, message lists, search, with the words found marked in the subject and a line of the text, messages with their attachments, and threads, and it can ask for what has changed since it last looked instead of reading everything again. It can mark messages read or flagged, move them and delete them, save messages it writes, such as drafts with attachments, to a folder, and make, rename, move and delete folders. It can see how much of the mailbox's quota is used, where the provider tells. It can send mail through the provider's submission server, as any of the addresses you allow, and have the sent message filed where it asks, usually in Sent. Each change is made on the mail server at once. New mail, deletions and changes of flags made elsewhere show up within seconds in a watched folder; in other folders within a minute, or for flags within a quarter of an hour.

The app hears of changes by push, so it can stay closed: it subscribes through its UnifiedPush distributor, and Kittiwake posts an encrypted message there each time something it asked about changes. An app that keeps a connection open can use the event source instead, which needs no push server.

JMAP mode listens for plain HTTP on your network. It needs a reverse proxy in front that serves TLS, because JMAP apps refuse a server without it.

1. Add a `[jmap]` section to `kittiwake.toml` with the address to listen on, the `https://` address your proxy serves it at, and where to keep the index and its key, and an `[account.jmap]` section under the account, with `smtp` in the account for sending (see [Configuration](#configuration)).
2. Make the key the index is encrypted with:

   ```sh
   ./kittiwake -config kittiwake.toml key generate
   ```

3. Make a password for each device that will sign in:

   ```sh
   ./kittiwake -config kittiwake.toml device add personal phone
   ```

   It is printed once and not kept, only a hash of it. Each device gets its own, and `device remove personal phone` takes one away without touching the others or the mailbox. `device list personal` shows them.
4. Point the proxy at the `listen` address and start Kittiwake. On the first start it reads the whole mailbox into the index, which takes a while for a large one.
5. In the app, add a JMAP account with the proxy's address as the server, the mailbox address as the username, and the device password.
6. For push, list the push server the app's distributor uses in `[push] allowed_hosts`, ntfy for instance. An app can only subscribe through a push server listed there.

- The index holds which message is where, its header fields and a summary of its structure, never the messages themselves. Folder names, header fields and the summaries are encrypted with the key. A copy of the index file, in a backup for instance, gives none of them away, but the key is on the same machine, so this does not protect against someone who controls it. Kittiwake makes the index, and the two files SQLite keeps beside it while it runs, readable by its own user alone.
- The index can be deleted at any time while Kittiwake is stopped. It is built again from the mailbox, and apps then start over with it. An index made by an earlier Kittiwake is kept and brought up to date at the next start, which for a large mailbox takes a little longer that once.
- Keep the key file private (`chmod 600`). Without it the index cannot be read; delete the index and make a new key if it is lost.
- Kittiwake changes the mailbox only when the app asks. Reading a message leaves it unread on the server until the app marks it read. A message deleted in the app is deleted on the server for good; apps usually move it to the trash first. On a server without UIDPLUS, a deleted or moved message is only marked deleted there, since removing it would also remove what other mail programs have marked deleted; it disappears from the app at once, and from the server when another program empties the folder.
- Push messages are encrypted to keys the app makes, so the push server cannot read them, and they only carry the new state of what changed: no subject, no sender. An app that offers no keys is refused, unless `allow_plaintext_push` is on.
- Besides the connection for each watched folder, JMAP mode opens up to three to the mail server as they are needed: two to read what apps ask for and make their changes, and one to keep the index in step, which apps cannot hold up.
- A request that stops moving, a message half uploaded or a download nobody takes, is dropped after two minutes without a byte. One that is slow but moving is never cut short. Removing a device also ends what its open connections are told, at the next thing they would have heard.
- A push subscription belongs to the device that made it and is removed with the device. It lasts 30 days at most; apps renew theirs.
- The app is offered an identity for each address in `addresses`. It can change their names and signatures, and make identities of its own for any address the setting allows; it cannot remove those the setting names. The identity for an address taken out of the setting goes at the next start.
- Sending goes straight to the provider's submission server, logged in as the mailbox: Kittiwake keeps no queue. The message goes without its Bcc field, from an address of the identity the app chose, and the provider decides whether it accepts it. If the provider refuses a recipient, nothing is sent and the app is told which. If the provider never confirms a message, the app is told that it may have been sent, so check before sending it again.
- Kittiwake files no copy of a sent message itself: the app does, usually by moving its draft to Sent. A provider that also keeps a copy of what it sends would leave two.

## Configuration

Configuration is a single TOML file. [`kittiwake.example.toml`](kittiwake.example.toml) is a starting point. These settings exist today.

`[[account]]` describes a mailbox. One account is supported for now.

| Setting | Meaning |
| --- | --- |
| `name` | A label for the account in logs |
| `imap` | The IMAP server as `host:port`. Kittiwake speaks TLS from the first byte, which is normally port 993; STARTTLS is not supported |
| `smtp` | The submission server JMAP apps send through, as `host:port`, logged in with the same username and password. Port 465 starts with TLS, any other port must offer STARTTLS, and nothing is sent without one or the other. Optional; without it the account cannot send |
| `smtp_tls` | `"implicit"` to start with TLS or `"starttls"` to ask for STARTTLS, whatever the port. Only needed for an unusual port |
| `username` | The login name for the mailbox |
| `password_file` | A file holding the password alone on one line. A relative path is taken from the folder the configuration file is in |
| `password_env` | The name of an environment variable holding the password, as an alternative to `password_file` |
| `watch` | The folders to watch. Defaults to the inbox. Each folder holds one connection to the server |

`[account.wake]` switches Wake mode on for the account above it.

| Setting | Meaning |
| --- | --- |
| `url_file` | A file holding the wake address alone on one line, with a relative path treated like `password_file` |
| `url_env` | The name of an environment variable holding the wake address, as an alternative to `url_file` |
| `enabled` | Set to `false` to switch the mode off without removing the section |

`[account.notify]` switches Notify mode on for the account above it.

| Setting | Meaning |
| --- | --- |
| `url_file` | A file holding the address of the ntfy topic alone on one line, with a relative path treated like `password_file` |
| `url_env` | The name of an environment variable holding the address, as an alternative to `url_file` |
| `token_file` | A file holding an access token for the ntfy server alone on one line. Leave it out if the server asks for none |
| `token_env` | The name of an environment variable holding the token, as an alternative to `token_file` |
| `content` | How much of a message a notification shows: `"none"` (the default), `"sender"` or `"sender+subject"` |
| `enabled` | Set to `false` to switch the mode off without removing the section |

`[account.jmap]` serves the account above it over JMAP. It needs a `[jmap]` section.

| Setting | Meaning |
| --- | --- |
| `name` | The name shown with the account's addresses as the sender of its mail. Optional |
| `addresses` | The addresses mail may be sent from, each of which the app is offered as an identity. An entry like `"*@example.org"` allows any address in that domain, for which the app can make identities of its own. Only the mail provider knows which addresses it accepts, so list those it does. Defaults to the `username`, if that is an address |
| `enabled` | Set to `false` to switch the mode off without removing the section |

`[jmap]` sets up the JMAP server, which serves every account with an `[account.jmap]` section.

| Setting | Meaning |
| --- | --- |
| `listen` | The address to listen on as `host:port`, for plain HTTP from your reverse proxy |
| `public_url` | The `https://` address apps reach the server at through the proxy. The addresses Kittiwake hands to apps are made from it |
| `index` | The index file, with a relative path treated like `password_file`. It is made if it does not exist |
| `index_key_file` | A file holding the index key alone on one line, made with `kittiwake key generate` |
| `index_key_env` | The name of an environment variable holding the key, as an alternative to `index_key_file`. `kittiwake key generate` then prints a new key |
| `allow_plaintext_push` | Set to `true` to accept push subscriptions from apps that give no encryption keys. Their push messages then pass the push server unencrypted. Defaults to `false` |

`[push]` governs every push message Kittiwake sends.

| Setting | Meaning |
| --- | --- |
| `allowed_hosts` | The hosts Kittiwake may post to, each as a name or address with an optional port, which is 443 if left out. Anything else is refused, and so is anything that is not HTTPS. Redirects are never followed. In JMAP mode, apps can only subscribe to push through a host listed here |

Secrets are read from files or environment variables, never written in the config itself. A setting Kittiwake does not recognise is an error, so a typing mistake cannot pass unnoticed.

Sending, in a later step, will add an `smtp` setting to `[[account]]`.

## Security

Kittiwake holds the credentials for your mailbox, and in JMAP mode all of your mail passes through it. Treat the machine it runs on as you would the mailbox itself.

- Run it in its own container or virtual machine, with outbound access limited to your mail provider and your push server.
- Use an app-specific password for the mailbox where your provider offers one.
- A wake address is a secret. Anyone who has it can make your phone check for mail, though they cannot read anything.
- The address of a notification topic is a secret too, unless the push server limits who may subscribe. Anyone who has it can read the notifications, and what they show is up to the `content` setting.
- Do not expose JMAP mode to the internet. Apps sign in with a device password, never the mailbox password, and failed sign-ins are limited, but the server is meant for your own network.
- The index key is a secret. With it and a copy of the index, the header fields of your mail can be read.

## Non-goals

- Kittiwake is not a mail server. It never receives mail from the internet.
- It is not a hosted or multi-tenant service. It serves the accounts in its config file.
- It does not provide calendars or file storage.

## The name

A kittiwake is a small seabird, a relative of the terns, and its name happens to end in "wake".

## Licence

Kittiwake is licensed under the GNU Affero General Public License v3.0. See [LICENSE](LICENSE) for the full text.
