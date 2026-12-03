# Common tasks

The home screen (`cchp`) covers these with lists you can search with `/`.
The commands below do the same from the prompt.

## Usage

```
cchp usage summary                        # today, this week, this month
cchp usage by-model --start 2026-10-01T00:00:00Z
cchp usage trend --granularity day
```

Costs are in credits. Add `--json` to any command for exact numbers.

In the home screen, **See usage** opens a dashboard with a daily heatmap.
Use `Tab` for requests/tokens/cost, the arrows to select a day, `1`/`2`/`3`
for today/week/month, and `PgUp`/`PgDn` to scroll. Calendar days use UTC.

## Balance and packages

```
cchp billing wallet                      # your balance and owned packages
```

Choose **My account** from the home screen, or press `a` on the usage
dashboard, to see remaining package credits, periodic allowances and expiry.
Your wallet balance and package allowances are separate. Viewing them requires
`wallet:read`; these screens do not make purchases or change your account.

## Providers

```
cchp providers list
cchp providers get <provider-id>
cchp providers test <provider-id>         # checks the provider answers; changes nothing
cchp providers report <provider-id>       # each key's requests, health and multipliers, last 24 hours
```

## Provider keys

```
cchp keys list --provider-id <provider-id>
cchp keys disable <provider-id> <key-id>  # stop using a key for now
cchp keys enable <provider-id> <key-id>
cchp keys health                          # recent health of every key
```

## Provider tests

```
cchp provider-tests overview              # pass rate, test cost and keys that keep failing
cchp provider-tests tasks                 # scheduled tests and their latest results
cchp provider-tests key-states --provider-id <provider-id>   # latest result of each key
cchp provider-tests runs --limit 20       # scheduled, manual and recovery runs
```

Provider tests replace the key health checks of earlier CCHP versions. A
manual test (`cchp provider-tests start-run`) sends real requests to the
upstream, so it needs `--allow-write` in agent mode.

## LLM tokens

```
cchp llm-tokens list
cchp llm-tokens create --body-file token.json --secret-out token-secret.json
```

The new token's secret is shown once. With `--secret-out` cchp saves it in a
file only you can read; without it, cchp shows it on screen once.

## Generate images and videos

Sign in with a management token on a server with Create enabled. `create models`
returns available models in recommendation order, their supported options (including
`aspectRatiosByResolution` when resolution tiers constrain aspect ratios) and
the server's typical and upper-percentile durations (`estimateP50Ms` and
`estimateP90Ms`). `create estimate` estimates cost. Use `create bootstrap` to
see organization defaults and input limits.

```sh
cchp create models
cchp create generate 'A night market in the rain' --reference street.png --params '{"count":2}' --wait --allow-write
cchp create generate 'Animate this scene' --type video --reference-url https://example.com/scene.png --wait --allow-write
cchp create history
cchp create turns SESSION_ID
cchp create wait TURN_ID
cchp create task TASK_ID
cchp create task-file TASK_ID FILE_ID --output image.png
```

Local reference images passed with `--reference` are sent directly with the
prompt in a single `multipart/form-data` request; CCHP does not store
user-uploaded attachments. For external HTTPS reference images or videos (when
supported by the model), pass `--reference-url URL` or `--reference-video-url URL`.
To reuse a previously generated result, pass `--result TASK_ID:FILE_ID`. For
full control (such as `first_frame` / `last_frame` video roles), use
`create submit --body-file request.json --form-file file_0=frame.png --allow-write`.
`cchp schema submitCreateTurn` lists the payload fields.

Without `--wait`, submission returns the turn ID immediately. Polling an
existing turn never submits another generation. `create retry TURN_ID
--allow-write` starts a billable attempt with the failed turn's original
session, model, parameters and inputs when the failure allows retrying. Because
CCHP does not store uploaded reference files, pass `--reference FILE` (in the
original order) when retrying a turn that had local uploads.

To give a gateway client a temporary credential, issue a single-model key:

```sh
cchp create token --model MODEL_ID --secret-out key.json --allow-write --confirm createLLMToken
```

`key.json` contains the gateway credential in `values.plaintext`. It expires
after 15 minutes. In `create generate --key KEY_ID`, pass its **ID** from the
issuance response. The control plane uses your management sign-in for history,
polling and downloads. The separate `create agent-prompt` operation issues a
least-privilege Create management token for an external agent.

## Recent requests

```
cchp requests list --limit 20
cchp requests get <request-id>
cchp requests attempts <request-id>       # each upstream try, in order
```

Lists show one page. Add `--page-limit 5` for more pages, or pass the cursor
cchp prints to continue.

## Changes need a confirmation

Commands that delete or replace something ask before they run. Scripts confirm
with `--confirm <operationId>`; `cchp commands show <operationId>` prints the
exact flags.
