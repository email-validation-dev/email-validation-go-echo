// Package evecho checks the email address of an Echo request with the email-validation.org API, before your
// handler runs: a middleware, and an echo.Validator that checks the struct fields tagged `ev:"email"` after binding.
//
// By default only a definite invalid address is refused (Config.Block), and a check that cannot be made (our API
// slow, down, out of credits, rate limited) lets the request go on (fail open). One POST /v1/validate per address,
// never retried; the middleware puts the outcome on the context, so the handler (and the validator, through
// c.ValidateCtx) can use the result without a second call.
//
//	ck, err := evecho.New(evecho.Config{StopOnRemove: true}) // the API key from EV_API_KEY
//	if err != nil {
//		log.Fatal(err)
//	}
//	e := echo.New()
//	e.POST("/signup", signup, ck.Middleware())
package evecho

import (
	"context"
	"errors"
	"reflect"

	"github.com/labstack/echo/v5"
)

// Version is this package's version.
const Version = "1.1.4"

const platform = "echo"

// ContextKey is the echo.Context key under which the middleware stores the check's *Outcome (see FromContext).
const ContextKey = "email-validation"

// TagKey and TagValue mark the struct fields the Validator checks: `ev:"email"`.
const (
	TagKey   = "ev"
	TagValue = "email"
)

// defaultMultipartMemory is Echo's own limit for the multipart forms it parses.
const defaultMultipartMemory = 32 << 20

// maxDepth is how deep the Validator looks into nested structs.
const maxDepth = 8

// MiddlewareConfig says where the middleware finds the address and how it refuses. The zero value reads the
// body's "email" field and refuses with 422.
type MiddlewareConfig struct {
	// Field is the field holding the address: a top-level field of a JSON object body, a field of a url-encoded or
	// multipart form, or a query parameter (names match without regard to case, as Echo's binder does); every value
	// Echo's readers could take must agree. Default "email".
	Field string
	// Query reads Field from the query string only, never the body.
	Query bool
	// GetEmail finds the address yourself (a path parameter, a nested field); it replaces Field and Query. An error
	// counts as no address.
	GetEmail func(c *echo.Context) (string, error)
	// StatusCode is the HTTP status of a refusal, 400 to 499. Default 422. Failing closed is always 503.
	StatusCode int
	// OnBlocked answers a refusal yourself instead of the default JSON body: its error goes to Echo's error
	// handler (return err itself to let your HTTPErrorHandler answer: it has StatusCode and MarshalJSON). The next
	// handler does not run either way.
	OnBlocked func(c *echo.Context, err *BlockedError) error
	// MaxMultipartMemory is how much of a multipart form is held in memory while it is parsed (the rest goes to
	// temporary files). Default 32 MiB, Echo's own.
	MaxMultipartMemory int64
}

// Middleware checks the body's "email" field: Middleware() is MiddlewareWithConfig(MiddlewareConfig{}).
func (ck *Checker) Middleware() echo.MiddlewareFunc {
	return ck.MiddlewareWithConfig(MiddlewareConfig{})
}

// MiddlewareWithConfig checks the address before the next handler runs. No address lets the request go on (your own
// validation decides); a refused one is answered with StatusCode and {"error":{"code","message","status",
// "did_you_mean"}}. The request's context carries the check, so ck.Check(c.Request().Context(), sameAddress) or
// c.ValidateCtx(&form) in the handler sends nothing more. It panics at start-up for a StatusCode outside 400 to 499.
func (ck *Checker) MiddlewareWithConfig(mc MiddlewareConfig) echo.MiddlewareFunc {
	if mc.StatusCode != 0 && (mc.StatusCode < 400 || mc.StatusCode > 499) {
		panic("evecho: MiddlewareConfig.StatusCode must be 400 to 499")
	}
	field := mc.Field
	if field == "" {
		field = "email"
	}
	memory := mc.MaxMultipartMemory
	if memory <= 0 {
		memory = defaultMultipartMemory
	}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			r := c.Request()
			ctx := withMemo(r.Context())
			var value string
			var f found
			if mc.GetEmail != nil {
				c.SetRequest(r.WithContext(ctx))
				if v, err := mc.GetEmail(c); err == nil {
					value, f = v, foundOne
				}
			} else {
				// read on the incoming request, before WithContext copies it: a multipart form parsed here is then on
				// the request net/http's server cleans up, and on the copy the handlers get
				hadForm := r.MultipartForm != nil
				value, f = emailFromRequest(r, field, mc.Query, memory)
				if !hadForm && r.MultipartForm != nil {
					defer func() { _ = r.MultipartForm.RemoveAll() }() // the temporary files, whoever's request it was
				}
				c.SetRequest(r.WithContext(ctx))
			}
			var o *Outcome
			switch f {
			case foundNone:
				o = &Outcome{Skipped: SkipMissing}
			case foundMalformed:
				o = ck.notAnAddress()
			case foundUnsure:
				o = ck.unsure()
			case foundUnreadable:
				o = ck.unreadable()
				if value != "" && !o.Blocked {
					o = ck.Check(ctx, value)
				}
			default:
				o = ck.Check(ctx, value)
			}
			c.Set(ContextKey, o)
			if !o.Blocked {
				return next(c)
			}
			be := newBlockedError("", o, mc.StatusCode)
			if mc.OnBlocked != nil {
				return mc.OnBlocked(c, be)
			}
			return c.JSON(be.StatusCode(), be)
		}
	}
}

// FromContext is the outcome the middleware stored on c, if it ran.
func FromContext(c *echo.Context) (*Outcome, bool) {
	o, ok := c.Get(ContextKey).(*Outcome)
	return o, ok && o != nil
}

// Validator is an echo.Validator: Next's checks first (your go-playground/validator wrapper, say), then ours on
// every string or *string field tagged `ev:"email"`, nested structs and pointers to them included (not inside
// slices, arrays or maps, nor in unexported embedded structs). A refused field is a *BlockedError
// (StatusCode 422 or 503, MarshalJSON), which Echo's default error handler answers as the middleware does.
type Validator struct {
	ck   *Checker
	next echo.Validator
}

// NewValidator makes the Validator; next may be nil. Set it as echo.New().Validator.
func NewValidator(ck *Checker, next echo.Validator) *Validator { return &Validator{ck: ck, next: next} }

type validatorCtx interface {
	ValidateCtx(ctx context.Context, i any) error
}

// Validate checks i without a request's context: c.Validate(&form) calls it. Prefer c.ValidateCtx(&form), which
// reuses the middleware's check of the same address.
func (v *Validator) Validate(i any) error { return v.ValidateCtx(context.Background(), i) }

// ValidateCtx checks i under the request's context: c.ValidateCtx(&form) calls it.
func (v *Validator) ValidateCtx(ctx context.Context, i any) error {
	if v.next != nil {
		var err error
		if n, ok := v.next.(validatorCtx); ok {
			err = n.ValidateCtx(ctx, i)
		} else {
			err = v.next.Validate(i)
		}
		if err != nil {
			return err
		}
	}
	return v.walk(ctx, reflect.ValueOf(i), "", 0)
}

// walk checks the tagged fields of a struct (or a pointer to one), in field order; the first refusal ends it.
func (v *Validator) walk(ctx context.Context, rv reflect.Value, prefix string, depth int) error {
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct || depth > maxDepth {
		return nil
	}
	rt := rv.Type()
	for i := range rt.NumField() {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		fv := rv.Field(i)
		name := prefix + sf.Name
		if sf.Tag.Get(TagKey) == TagValue {
			if fv.Kind() == reflect.Pointer && fv.Type().Elem().Kind() == reflect.String {
				if fv.IsNil() {
					continue
				}
				fv = fv.Elem()
			}
			if fv.Kind() != reflect.String {
				// a programming mistake, not a visitor's: Echo answers it with 500
				return errors.New("evecho: the field " + name + " is tagged ev:\"email\" but is not a string or *string")
			}
			if o := v.ck.Check(ctx, fv.String()); o.Blocked {
				return newBlockedError(name, o, 0)
			}
			continue
		}
		if err := v.walk(ctx, fv, name+".", depth+1); err != nil {
			return err
		}
	}
	return nil
}
