# email-validation.org for Echo

An [Echo](https://echo.labstack.com/) middleware that checks the email address of a request with the
[email-validation.org](https://email-validation.org/) API before your handler runs, and an `echo.Validator` that
checks the struct fields tagged `ev:"email"` after binding. **By default only a definite `invalid` address is
refused**; `disposable`, `catch_all`, `unknown` and `valid` go through unless you list them. **If our API is slow,
down, out of credits or rate limited, the request goes on** (fail open), and the handler can see why. One
`POST /v1/validate` per address, never retried and never batched.

Go 1.25 or later (Echo v5's own minimum), Echo v5 (v5.4.7 or later: `go.mod` asks for v5.4.7; Echo v4 is not
supported: v5 changed `echo.Context` to a struct). The API calls go through our Go SDK
(`email-validation.org/go/emailvalidation` v1.3.1). Not yet tried in a real production app.

**Have an Echo v5 older than v5.4.7? Update it: `go get github.com/labstack/echo/v5@v5.4.7`.** Older versions have
[published weaknesses](https://github.com/labstack/echo/security/advisories) of high severity, in Echo itself and not in
this module.

## Install

In your app's module (the folder that holds its `go.mod`):

```bash
go get email-validation.org/go/evecho
```

Setup guide: https://email-validation.org/docs/guides/echo/. After you write the code below, `go mod tidy` records what it imports.

## Quick start

```go
package main

import (
	"log"
	"net/http"

	"email-validation.org/go/evecho"
	"github.com/labstack/echo/v5"
)

type signup struct {
	Email string `json:"email" ev:"email"`
}

func main() {
	ck, err := evecho.New(evecho.Config{StopOnRemove: true}) // the API key from EV_API_KEY
	if err != nil {
		log.Fatal(err)
	}
	e := echo.New()
	e.Validator = evecho.NewValidator(ck, nil) // or wrap your own: evecho.NewValidator(ck, yourValidator)
	e.POST("/signup", func(c *echo.Context) error {
		var form signup
		if err := c.Bind(&form); err != nil { // the body is still readable after the middleware
			return err
		}
		if err := c.ValidateCtx(&form); err != nil { // reuses the middleware's check: nothing more is sent
			return err
		}
		o, _ := evecho.FromContext(c) // the check's outcome: the result, or why there is none
		return c.JSON(http.StatusCreated, map[string]any{"created": true, "checked": o.Result != nil})
	}, ck.Middleware())
	log.Fatal(e.Start(":8080"))
}
```

Create a key on the [API keys page](https://email-validation.org/app/api-keys/) (the default permission **Validate
addresses** is enough; a daily credit cap is wise) and start the app with it in the environment, never in code:
`EV_API_KEY=… go run .`. The free test addresses cost no credit and contact no mail server:

```bash
curl -s localhost:8080/signup -H 'content-type: application/json' -d '{"email":"accepted@sandbox.email-validation.org"}'
# {"checked":true,"created":true}
curl -s localhost:8080/signup -H 'content-type: application/json' -d '{"email":"no_mailbox@sandbox.email-validation.org"}'
# {"error":{"code":"email_invalid","message":"This address cannot receive email. Please check it for typos.","status":"invalid","did_you_mean":null}}
```

The second answers with HTTP 422, and the handler does not run. You can use the middleware or the validator alone.

## Settings (`evecho.Config`)

| Field | Default | What it does |
| --- | --- | --- |
| `APIKey` | `EV_API_KEY` | Your secret key. Without one your program starts all the same, but nothing is checked: every address goes on (503 with `FailClosed`), the outcome says `Skipped: "missing_key"`, and `New` logs one warning line. |
| `EU` | `false` | Checks go to `https://api-eu.email-validation.org` (EU data residency; the same key and credits). |
| `Block` | `[invalid]` | The statuses that refuse an address. `[]emailvalidation.Status{}` refuses none. An `unknown` result our side could not finish (reason `timeout` or `internal_error`) never refuses. |
| `StopOnRemove` | `false` | `true`, as in the quickstart, also refuses every result whose action is `remove`, whatever its status and whatever `Block` says: a known spam trap or complainer is `valid` with `remove`. An `unknown` result is never refused by it. |
| `FailClosed` | `false` | Refuse with 503 `email_unavailable` when the check cannot be made. |
| `ServerTimeout` | 5 | Seconds our API may spend on the check, 5 to 15. |
| `Timeout` | 8 s | How long to wait for our answer (`ServerTimeout` + 3 s when that is more), so a slow check comes back `unknown` (free) instead of failing open. |
| `HTTPClient` | ours | Only its `Transport` is used (a proxy, your TLS settings), under ours: the key goes only to our two API hosts, with this package's `User-Agent`, and redirects are never followed. |
| `Logger` | `slog.Default()` | One warning line per check that could not be made, with our error code, the HTTP status and our request id; never the address or the key. `slog.New(slog.DiscardHandler)` logs nothing. |

`New` checks these once at start-up and returns an error for a mistake (a key with a space in it, an unknown status, a
timeout out of range), instead of letting requests through unchecked. Create the `Checker` once and share it.

## The middleware

`ck.Middleware()` reads the `email` field everywhere Echo's own readers (`c.Bind`, `c.FormValue`, `c.QueryParam`)
could take it from: the query string; a top-level field of a JSON object body, whatever its `Content-Type` says; a
field of a url-encoded or multipart form, read by net/http itself. Names match without regard to case, as Echo's
binder does. When these places hold two different addresses (one in the query string, one in the body, say), the
request is refused as not an address: the binder would pick one of them, maybe the one not checked. Per route
(`e.POST(path, h, ck.Middleware())`), per group, or app-wide with `e.Use`. `ck.MiddlewareWithConfig(cfg)` takes:

- `Field`: another field name; `Query: true` reads it from the query string only, never the body;
- `GetEmail func(c *echo.Context) (string, error)`: find it yourself (`c.Param("email")`, a nested field, a lookup);
  an error counts as no address;
- `StatusCode`: the status of a refusal, 400 to 499 (default 422; failing closed is always 503);
- `OnBlocked func(c *echo.Context, err *evecho.BlockedError) error`: answer a refusal yourself, or `return err` to
  let your `HTTPErrorHandler` answer it (it has `StatusCode()` and `MarshalJSON()`, which Echo's default handler
  uses); the next handler does not run either way;
- `MaxMultipartMemory`: how much of a multipart form is held in memory (default 32 MiB, Echo's).

What happens:

- **No address** (absent, `null`, blank, or a body of a kind the middleware does not read, such as XML, or
  `multipart/mixed` read with `c.Request().MultipartReader()`): the request goes on, nothing is sent; your own
  validation decides. `FromContext` says `Skipped: "missing"`.
- **Not an address** (a number, over 254 bytes, not shaped `x@y`): refused with `email_not_an_address`, nothing sent
  (when `invalid` is in `Block`, or with `StopOnRemove`).
- **More than one address**, or an address in an array or object: refused the same way, unless `Block` is empty and
  `StopOnRemove` is off. A blank value, or a word without an `@`, beside an address does not count.
- **A result whose status is in `Block`**, or whose action is `remove` with `StopOnRemove`: refused with
  `email_<status>`, the status and our `did_you_mean`. A `valid` address refused only for its action gets the code
  `email_refused`, no status and "Please use a different email address.". `err.Outcome.Result` has the whole result for
  your own code: do not show it to the person.
- **No result** (timeout, no connection, 429/503, any error answer): the request goes on, or 503 with `FailClosed`.
  After a 429 or 503 no check is sent for its `Retry-After` (30 s without one, at most 300 s).
- **A body it cannot read** (a JSON object or url-encoded form over 1 MiB, a read error, a multipart form that is broken
  and holds no JSON object with the field): the request goes on with one warning line, or 503 with `FailClosed`.
  `FromContext` says `Skipped: "unreadable"`. Where it goes on, an address in the query string is still checked.

The body stays readable afterwards, as if nobody had read it (up to 1 MiB is read, and it reaches the handler whole).
A multipart form is parsed into `c.Request().MultipartForm`, where Echo's binder reads it, and its temporary files
are removed when the handler returns.

**Re-check the address you bind.** `c.Bind` also decodes XML, which the middleware does not read, and a body over
1 MiB lets the request go on when failing open. So after binding, call `c.ValidateCtx(&form)` with the validator
below, as the quick start does: it checks the bound address under the request's context (free: no second request
when the middleware checked the same address). Without the validator, `ck.Check(c.Request().Context(),
form.Email).Blocked` does the same. That way the address your handler uses is always the one checked.

**Where to put it:** after the steps that may refuse a request for free (auth, rate limits), only on the routes where
an address is entered (sign-up, invitations, contact forms). A completed check costs a credit; `unknown` results are
free.

**The outcome** (`evecho.FromContext(c)`): `Result` (our full result: status, reason, `did_you_mean`, …) or `Skipped`
(why there is none) and `Err` (the SDK's error: our code and request id). In the handler,
`ck.Check(c.Request().Context(), sameAddress)` reuses the middleware's check instead of sending it again.

## The validator

`evecho.NewValidator(ck, next)` is an `echo.Validator`. `c.ValidateCtx(&form)` (or `c.Validate(&form)`) runs
`next` first when you give one (your go-playground/validator wrapper, say), then checks every `string` or `*string`
field tagged `ev:"email"`, in field order, in nested structs and pointers to them too (not inside slices, arrays or
maps, nor in unexported embedded structs). A refused field is a `*evecho.BlockedError`
(`Field` is its path, such as `Billing.Email`), which Echo's default error handler answers with 422 and the same body
as the middleware. Empty and nil fields send nothing (your own validation decides). `c.ValidateCtx` passes the
request's context, so behind the middleware the same address is not sent again; `c.Validate` has no request context
and checks again. A tagged field that is not a string is a programming mistake: an error (500), not a refusal.

## Licence

Licence: MIT (see `LICENSE`).

Copyright Email Validation LLC.
