# Usage estimates and provider reports

`coop usage` shows each account's limits, then estimates what your last 30 days of agent sessions
would cost at standard API prices. The estimate, shown as `≈$.../30d`, isn't what you paid. To see
the API spend your provider reports,
[connect an API billing source](#connect-an-api-billing-source).

```bash
coop usage                   # every account
coop usage codex             # Codex's accounts only
coop usage codex@personal    # one account's limits and history
```

The estimate is based on agent sessions on this computer, including ones on a subscription. It
leaves out what you use in the provider's website or apps, or on other computers. co:op reads its
own session histories and each agent CLI's history in these folders:

| Provider | Default history home | Override |
|---|---|---|
| Claude | `~/.claude` | `CLAUDE_CONFIG_DIR` |
| Codex | `~/.codex` | `CODEX_HOME` |
| Antigravity | `~/.gemini` | none |
| Grok | `~/.grok` | `GROK_HOME` |

In Antigravity's folder, co:op reads the conversation transcripts under `antigravity-cli/brain/`.

If you set an override, co:op reads both folders when they differ. It changes neither folder, and
counts a request copied into both only once.

A deleted history or a model with no known price leaves a gap. co:op marks an estimate with a gap
as `partial`, and never counts missing or unpriced history as zero. The turn summaries co:op saves
have no prices, so the totals leave them out.

Codex's automatic approval reviewer (`codex-auto-review`) has no published price. co:op prices it
as GPT-5.6 Luna, the model Codex runs for the same review on an API key.

co:op assigns a request to an account only when it finds the request in exactly one co:op account:

| Where co:op finds the request | Where it appears |
|---|---|
| in exactly one co:op account | under that account |
| in two accounts | unassigned |
| only in a CLI's own history | `Unassigned local usage` |
| in a shared editor session history | `Unassigned editor usage` |

A request found only in a CLI's own history stays unassigned, because your current sign-in can't
show which account made an old request. Provider subtotals and the total count unassigned history
once.

co:op caches the token records it parses under `usage-cache` in `~/.local/state/coop`, so later
checks read only the changed files. The cache holds no conversation text. A finished check of every
provider removes everything in the cache it did not use: the records of deleted files, empty
folders, and any file or folder co:op did not write there.

## Account limits

Unlike the estimate, limits come from the provider and cover the whole account. Claude and Codex
also show available resets and their reported expiry dates when the provider supplies them.
Checking usage never redeems a reset. Credits appear in the provider's own units, not dollars.

co:op checks the limits of the accounts it manages using credentials that stay on your computer,
and sends no model prompt.

An API-key account has no subscription limits to report, but its token history can still be priced.

## Connect an API billing source

A provider report shows the API spend of an organization or team, as the provider reports it. The
amount can include other applications and devices in that organization or team. It doesn't include
personal subscriptions or ChatGPT or Claude web activity. co:op calls no billing API until you add
a source.

To add one, create `usage-reports.json` in co:op's settings folder:

- `$COOP_HOME/` if you set `COOP_HOME`
- `$XDG_CONFIG_HOME/coop/` if you set the XDG config home
- `~/.config/coop/` otherwise

The file must be a regular file, not a symlink:

```json
{
  "reports": [
    {
      "provider": "codex",
      "name": "work",
      "organization": "org-example",
      "key_env": "COOP_REPORT_OPENAI_KEY"
    },
    {
      "provider": "claude",
      "name": "work",
      "key_env": "COOP_REPORT_CLAUDE_KEY"
    },
    {
      "provider": "grok",
      "name": "work",
      "team": "your-team-id",
      "key_env": "COOP_REPORT_XAI_KEY"
    }
  ]
}
```

The file can define one source per provider:

| Key | Providers | What it sets |
|---|---|---|
| `provider` | all | `codex`, `claude`, `grok` or `antigravity` |
| `name` | all | a label for the source. It doesn't select a co:op account. |
| `key_env` | `codex`, `claude`, `grok` | the host environment variable that holds the reporting key |
| `organization` | `codex` | the OpenAI organization ID |
| `team` | `grok` | the xAI team ID |

`antigravity` takes other keys, described in [Google billing exports](#google-billing-exports).

Set the environment variables listed as `key_env` in the shell where you run co:op:

```bash
export COOP_REPORT_OPENAI_KEY=…
export COOP_REPORT_CLAUDE_KEY=…
export COOP_REPORT_XAI_KEY=…
coop usage
```

Don't put the keys in this JSON file, your project or `agents/env`, which co:op passes into the
box. Reporting keys can have broader permissions than model API keys, so grant only the access
needed for reports. co:op keeps these keys out of provider folders and the box, and its error
messages include neither the key nor the provider's response body.

- OpenAI: use an organization Admin API key. `organization` selects the organization sent to the
  [Costs API](https://developers.openai.com/api/reference/resources/admin/subresources/organization/subresources/usage/methods/costs).
- Anthropic: use an organization Admin API key. The key determines the organization. Anthropic's
  [cost report](https://platform.claude.com/docs/en/manage-claude/usage-cost-api) excludes Priority
  Tier charges, so co:op marks this source as `partial`.
- xAI: use a separate Management API key authorized to read the configured team's
  [billing usage](https://docs.x.ai/developers/rest-api-reference/management/billing). Don't use an
  inference key. The report reads billing usage, not a prepaid balance.

## Google billing exports

For Google reports, set up a [standard Cloud Billing export](https://docs.cloud.google.com/billing/docs/how-to/export-data-bigquery)
yourself. co:op doesn't create the export, change its permissions or enable billing.

The `gcloud` account on your computer needs access to that export and permission to create BigQuery
query jobs in the selected project. If the configured email isn't signed in, run
`gcloud auth login`. This sign-in is separate from your Antigravity sign-in. co:op gets a fresh
short-lived access token through `gcloud auth print-access-token <email> --quiet`, and doesn't copy
a Google refresh credential.

Add the `antigravity` source, which reports Gemini API charges, to the same `reports` list:

```json
{
  "reports": [
    {
      "provider": "antigravity",
      "name": "work",
      "project": "my-gemini-project",
      "billing_table": "finops.billing.gcp_billing_export",
      "sku_ids": ["your-gemini-api-sku-id"],
      "location": "US",
      "gcloud_account": "billing@example.com",
      "maximum_bytes_billed": 104857600
    }
  ]
}
```

| Key | What it sets |
|---|---|
| `project` | the project whose charges co:op reports, and where it runs the query |
| `billing_table` | the export table, written as `project.dataset.table` |
| `sku_ids` | the SKU IDs of the charges to report, up to 100 |
| `location` | the BigQuery location the query runs in, such as `US` |
| `gcloud_account` | the `gcloud` account email that runs the query |
| `maximum_bytes_billed` | the most data one query can bill you for, in bytes, up to 1 GiB |

In your billing export, find the exact SKU IDs for the Gemini or Vertex API charges you want to
report, and replace the example SKU list with those IDs.

co:op uses a fixed query with your chosen project and SKU IDs as parameters. The query includes
their billing credits and accepts only USD billing. It doesn't include unrelated Vertex AI or cloud
services. If the query is incomplete, no rows match or the currency is unsupported, co:op shows the
report as unavailable, not as zero.

A query can cost money, even though co:op requests cached results. Google rejects a query that
exceeds `maximum_bytes_billed` without charging for it.

The report stays `partial`, because the export may lack some usage or older records, and your SKU
list may leave out charges.

## Reading the reports

Provider reports appear in their own section, without an approximation sign. co:op never adds them
to the estimates, because the two can cover the same requests and measure different things.

The amounts come from the provider's usage reports and aren't a final invoice. The provider may
still report requests late or revise costs. Each report covers 30 completed UTC days and excludes
the end date, while the estimates use a rolling 30-day window. `Checked` shows when co:op fetched
the report.

| A source shows | When |
|---|---|
| `partial` | the report has excluded usage or missing data |
| `unavailable`, never zero | access is denied, the report is malformed or truncated, or the currency is unsupported |

A failed source stays visible and makes the `Reported API spend` subtotal `partial` too. If no
source returns a usable report, co:op shows no subtotal.

A provider command such as `coop usage codex` shows only that provider's report. An account command
such as `coop usage codex@personal` doesn't request an organization report or assign its bill to
that account.
