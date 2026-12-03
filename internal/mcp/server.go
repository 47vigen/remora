// Package mcp serves remora's management tools over the Model Context Protocol: at /mcp on the main listener and
// over stdio by `remora mcp`. Every tool calls the management API through the generated client, so a tool call gets
// exactly the API's authentication, validation and errors.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/47vigen/remora/internal/api/gen"
	"github.com/47vigen/remora/internal/version"
)

// New returns the MCP server with every tool, each calling c.
func New(c *gen.ClientWithResponses) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "remora", Version: version.Version}, nil)
	addOverview(s, c)
	addRead(s, c)
	addConfig(s, c)
	addWrite(s, c)
	return s
}

// add registers a tool whose handler sees only its input, with the caller's Authorization (if any) in ctx.
// For typed struct outputs, its output schema is inferred with additionalProperties allowed so additive fields
// added in later releases never fail validation on stateless clients that cached an older tools/list response.
func add[In, Out any](s *sdk.Server, t *sdk.Tool, h func(ctx context.Context, in In) (Out, error)) {
	if t.OutputSchema == nil && reflect.TypeFor[Out]() != reflect.TypeFor[any]() {
		if schema, err := jsonschema.For[Out](nil); err == nil {
			allowAdditionalProperties(schema)
			t.OutputSchema = schema
		}
	}
	sdk.AddTool(s, t, func(ctx context.Context, req *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
		if req.Extra != nil {
			if v := req.Extra.Header.Get("Authorization"); v != "" {
				ctx = WithAuthorization(ctx, v)
			}
		}
		out, err := h(ctx, in)
		return nil, out, err
	})
}

// allowAdditionalProperties strips boolean `additionalProperties: false` from struct schemas while keeping typed
// map schemas (such as map[string]string) intact.
func allowAdditionalProperties(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if s.AdditionalProperties != nil {
		if isFalseSchema(s.AdditionalProperties) {
			s.AdditionalProperties = nil
		} else {
			allowAdditionalProperties(s.AdditionalProperties)
		}
	}
	for _, p := range s.Properties {
		allowAdditionalProperties(p)
	}
	allowAdditionalProperties(s.Items)
	for _, d := range s.Defs {
		allowAdditionalProperties(d)
	}
	for _, sub := range s.AnyOf {
		allowAdditionalProperties(sub)
	}
	for _, sub := range s.OneOf {
		allowAdditionalProperties(sub)
	}
	for _, sub := range s.AllOf {
		allowAdditionalProperties(sub)
	}
	allowAdditionalProperties(s.Not)
}

func isFalseSchema(s *jsonschema.Schema) bool {
	b, err := json.Marshal(s)
	return err == nil && string(b) == "false"
}

// check returns a generated response's success body, else an error carrying remora's message:
// "<message> (HTTP <status>)", or "HTTP <status>" when the body has none.
func check[T any](status int, ok *T, e *gen.Error, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	if ok != nil {
		return ok, nil
	}
	if e != nil && e.Error.Message != "" {
		return nil, fmt.Errorf("%s (HTTP %d)", e.Error.Message, status)
	}
	return nil, fmt.Errorf("HTTP %d", status)
}

// toolError is an error whose text is a sentence for the agent, capitalised and punctuated.
type toolError string

func (e toolError) Error() string { return string(e) }

// response is what every generated response has.
type response interface {
	StatusCode() int
	GetJSONDefault() *gen.Error
}

// ok200 is check for an operation whose success is 200 with a JSON body.
func ok200[T any](r interface {
	response
	GetJSON200() *T
}, err error,
) (*T, error) {
	if err != nil {
		return nil, err
	}
	return check(r.StatusCode(), r.GetJSON200(), r.GetJSONDefault(), nil)
}

// done is check for an operation whose success has no body.
func done(r response, err error) error {
	if err != nil {
		return err
	}
	if s := r.StatusCode(); s >= 200 && s < 300 {
		return nil
	}
	_, err = check[struct{}](r.StatusCode(), nil, r.GetJSONDefault(), nil)
	return err
}

var readOnly = &sdk.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}

func write(destructive bool) *sdk.ToolAnnotations {
	return &sdk.ToolAnnotations{DestructiveHint: new(destructive), OpenWorldHint: new(false)}
}
