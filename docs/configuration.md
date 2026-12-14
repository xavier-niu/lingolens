# Configuration

LingoLens is set up with command-line flags or environment variables, and an admin changes how it behaves in **Settings → Server** (see [Server settings](#server-settings)). In Docker, pass environment variables with `-e NAME=value` (or under `environment:` in Compose).

| Flag / env | Default | Meaning |
|---|---|---|
| `-addr` / `LINGOLENS_ADDR` | `127.0.0.1:8080` (`0.0.0.0:8080` in Docker) | Listen address |
| `-data` / `LINGOLENS_DATA` | `./data` (`/data` in Docker) | Holds `lingolens.db` and `secret.key` |
| `LINGOLENS_SECRET` | generated into `secret.key` | 32-byte key (hex or base64) that encrypts stored API keys |
| `LINGOLENS_ADMIN_EMAIL`, `LINGOLENS_ADMIN_PASSWORD` | unset | Create this admin on first start (only while there are no accounts) |
| `LINGOLENS_SECURE_COOKIES=1` | off | Mark the session cookie `Secure`; set it when serving over HTTPS (e.g. behind a TLS proxy). Without it, the cookie is still `Secure` when a trusted proxy sends `X-Forwarded-Proto: https` |
| `LINGOLENS_TRUSTED_PROXIES` | loopback and private addresses | Reverse proxies whose `X-Forwarded-For`, `X-Real-IP` and `X-Forwarded-Proto` are believed: addresses or CIDR ranges, separated by commas, or `none`. Sign-in limits count each client's address; behind a proxy that isn't trusted, every client looks like the proxy and shares one limit. See [Behind a reverse proxy](#behind-a-reverse-proxy) |
| `-static` / `LINGOLENS_STATIC_DIR` | embedded | Serve the UI from a directory instead, such as `web/dist` after `make ui` (no Go rebuild needed) |
| `LINGOLENS_FETCH_ALLOW_PRIVATE=1` | off | Let web-page import reach private and loopback addresses. For local testing only. |
| `LINGOLENS_DEV_FAKE=1` | off | Enables an offline "Fake" provider for UI development and tests. It does not translate. |

Everything a user saves lives in a SQLite database in the data directory. Keep it on a volume, and back up `secret.key` (or keep `LINGOLENS_SECRET`) together with the database: without it, stored API keys and the Turnstile secret can't be decrypted and must be entered again.

## Server settings

An admin changes these in **Settings → Server**; they apply at once, with no restart. Each can also be set in the environment, which wins: the page then shows it locked ("Set on the server"), so a server set up with environment variables works as before.

| Setting | Environment | Default | Meaning |
|---|---|---|---|
| Public URL | `LINGOLENS_PUBLIC_URL` | from each request | How people reach the app, e.g. `https://read.example.com`; used in the links returned to agents. Set it behind a proxy |
| Allow AI models on private networks | `LINGOLENS_MODEL_ALLOW_PRIVATE` (`1` or `0`) | off | Let AI base URLs reach private and loopback addresses, such as Ollama or LiteLLM on your own machine or network, and use the environment's `HTTPS_PROXY` for model calls. Turn it on only if everyone with an account may reach that network |
| Verify visitors at sign-in | `LINGOLENS_TURNSTILE_SITE_KEY`, `LINGOLENS_TURNSTILE_SECRET` | off | Sign-in and first-run setup ask [Cloudflare Turnstile](https://developers.cloudflare.com/turnstile/) whether the visitor is a person. In the environment it's on with both keys, and off (and locked) with one. See [Turnstile](#turnstile) |

`lingolens settings show` prints what an admin saved (in Docker: `docker exec lingolens /lingolens settings show`).

## Behind a reverse proxy

A reverse proxy (Caddy, nginx) connects to LingoLens from its own address and tells it the client's in `X-Forwarded-For`. LingoLens believes that header only from `LINGOLENS_TRUSTED_PROXIES`, by default loopback and private addresses: a proxy on the same machine, or the Docker host, which is where a published port's connections come from. Clients that reach LingoLens directly, from public addresses, can't pretend to be someone else.

- If people can reach LingoLens directly from a private network (at home, say) and you don't use a proxy there, set `LINGOLENS_TRUSTED_PROXIES=none`.
- If your proxy runs elsewhere, list its address: `LINGOLENS_TRUSTED_PROXIES=203.0.113.5`.
- If Cloudflare's proxy sits in front of yours, let your proxy pass on the visitor's address (Caddy: `trusted_proxies` with [Cloudflare's ranges](https://www.cloudflare.com/ips/), and `client_ip_headers CF-Connecting-IP`), or every visitor looks like a Cloudflare server.

## Turnstile

[Cloudflare Turnstile](https://developers.cloudflare.com/turnstile/) puts a "Verify you are human" check on the sign-in page, usually without a puzzle. It is off until an admin turns it on.

1. In the Cloudflare dashboard, open **Turnstile**, add a widget for your site's hostname (e.g. `read.example.com`), and copy its site key and secret key.
2. In LingoLens, open **Settings → Server**, turn on **Verify visitors at sign-in**, paste both keys and choose **Save**.
3. Complete the check that appears. It is drawn with the new site key and checked with the new secret, so it passes only if the keys belong together and allow this hostname; the keys are saved only then, and a mistake can't lock everyone out.

The secret key is stored encrypted, like API keys, and never sent back to the browser. The sign-in page then loads Cloudflare's script from `challenges.cloudflare.com`, and the server checks each attempt's token with Cloudflare (after the sign-in limits, before the password). If Cloudflare can't be reached, nobody can sign in until it can.

If the check ever locks everyone out (the widget was deleted in Cloudflare, say), turn it off on the server, where it takes effect within a few seconds:

```sh
lingolens settings turnstile off                        # in Docker: docker exec lingolens /lingolens settings turnstile off
```

Keys given in the environment (`-e LINGOLENS_TURNSTILE_SITE_KEY=… -e LINGOLENS_TURNSTILE_SECRET=…`) are used as given, without the check; remove them and restart to turn it off. Cloudflare's test keys, which always pass, are `1x00000000000000000000AA` (site) and `1x0000000000000000000000000000000AA` (secret).

## Accounts

**First admin.** A server with no accounts offers first-run setup in the browser, and anyone who reaches it first becomes admin. Finish it right after starting the server, or skip it by creating the admin before anyone can connect: set `LINGOLENS_ADMIN_EMAIL` and `LINGOLENS_ADMIN_PASSWORD`, or run `lingolens user add -admin -email you@example.com`. Setup closes for good once any account exists.

After that, accounts are created by an admin, either in **Settings → Members** or on the command line:

```sh
lingolens user add -email reader@example.com [-name "Mei"] [-admin]
lingolens user list
lingolens user passwd -email reader@example.com   # also signs them out everywhere and revokes their agent tokens
lingolens user delete -email reader@example.com   # deletes their shelf, known words and settings
```

In Docker, run these inside the container: `docker exec -it lingolens /lingolens user add -email reader@example.com`.

Passwords are prompted without echo, read from stdin when piped, or taken from `LINGOLENS_PASSWORD`. Users can change their own password in Settings.

Texts kept in a browser by older versions are moved into the account on its first sign-in.

## Through OpenRouter

A model on OpenRouter is often served by several providers, at different prices and speeds. With OpenRouter chosen, **Settings → AI Model** also shows:

- **Provider routing**: *Balanced* leaves the choice to OpenRouter, which weighs price against reliability. You can also prefer the *lowest price*, the *fastest output*, or the provider *quickest to start*.
- **Try first**: providers to use before any other, in order, by their OpenRouter slug (`deepinfra`, `novita`).
- **Never use**: providers to leave out.

If the provider chosen fails, OpenRouter uses the next one, so a request doesn't fail with it.

Each Ask AI conversation stays with one provider: its requests carry the conversation as their session, so later questions go where the earlier ones are cached, and cost less. A list in *Try first* keeps every request on its first provider anyway. Claude models are told to cache Ask AI conversations, which they don't do on their own; most other models cache by themselves. Glosses and word lookups aren't cached this way, since each of their prompts is new.

None of this is sent to other providers.

## Docker notes

Inside the container, `localhost` refers to the container itself. To reach Ollama or LiteLLM running on the host, use `http://host.docker.internal:…` as the API address (add `--add-host=host.docker.internal:host-gateway` on Linux), and turn on **Allow AI models on private networks** in **Settings → Server** (or set `LINGOLENS_MODEL_ALLOW_PRIVATE=1`): without it, AI base URLs can only lead to the public internet.

The server logs to standard error, so `docker logs lingolens` (or `docker compose logs lingolens`) shows it. When the AI model fails glosses, a look-up or an Ask AI answer, the log has a `glosses failed`, `look-up failed` or `Ask AI failed` line with the account's ID, the kind of API, model, host, HTTP status and the provider's message, so an admin can see why without the browser that met it. It never has the API key or the text being read. A `glosses abandoned` or `Ask AI abandoned` line means the browser, or a proxy in front of the server, hung up before the model answered; `after` says how long it had waited. While a model thinks, the server sends a blank line every 15 seconds, so proxies that give up on a silent connection (Cloudflare after 100 seconds, nginx after 60 by default) keep it open. To see only those lines: `docker logs lingolens 2>&1 | grep -E 'failed|abandoned'`.

Images are published to Docker Hub as [`xavierniu/lingolens`](https://hub.docker.com/r/xavierniu/lingolens) for `linux/amd64` and `linux/arm64`. Tags: `latest` (the default branch), `X.Y.Z` and `X.Y` (releases), the branch name, and the short commit SHA.

To build the image yourself:

```sh
docker build -t lingolens .
docker run -d -p 8080:8080 -v lingolens-data:/data lingolens
```
