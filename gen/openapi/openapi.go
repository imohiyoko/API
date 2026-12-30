// Package openapi は、マニフェストから公開範囲ごとの OpenAPI 3.1 を作る（design.md 5.2）。
// ある公開範囲の文書には、その公開範囲に REST で出す操作と、その公開範囲に見えるフィールドだけが載る。
package openapi

import (
	"encoding/json"
	"fmt"

	"github.com/imohiyoko/API/manifest"
)

// Info は文書の info。
type Info struct {
	Title   string
	Version string
	// Server は REST の口を置く所（servers の url。例：/api/crm/v1）。空なら書かない。
	Server string
}

type obj = map[string]any

// Generate は audience の OpenAPI 3.1 を JSON で返す。キーの順は決まっていて、同じ入力なら同じバイト列になる。
func Generate(m *manifest.Manifest, audience string, info Info) ([]byte, error) {
	if m.Rank(audience) < 0 {
		return nil, fmt.Errorf("openapi: unknown audience %q", audience)
	}
	if info.Title == "" {
		info.Title = "API"
	}
	if info.Version == "" {
		info.Version = "0.0.0"
	}
	visible := func(min string) bool { return m.Visible(min, audience) }
	paths := obj{}
	for i := range m.Operations {
		op := &m.Operations[i]
		if !op.Exposed(audience, manifest.REST) {
			continue
		}
		method, path, err := op.ResolveHTTP()
		if err != nil {
			return nil, fmt.Errorf("openapi: %s: %w", op.Name, err)
		}
		item, _ := paths[path].(obj)
		if item == nil {
			item = obj{}
			paths[path] = item
		}
		item[lower(method)] = operation(op, audience, method, visible)
	}
	doc := obj{
		"openapi": "3.1.0",
		"info": obj{
			"title":       info.Title,
			"version":     info.Version,
			"description": fmt.Sprintf("Audience: %s. Generated from the API manifest; do not edit.", audience),
		},
		"paths": paths,
		"components": obj{
			"securitySchemes": obj{
				"bearer": obj{"type": "http", "scheme": "bearer"},
			},
			"schemas": obj{
				"Error": obj{
					"type":     "object",
					"required": []string{"error"},
					"properties": obj{
						"error":   obj{"type": "string"},
						"message": obj{"type": "string"},
						"reasons": obj{"type": "array", "items": obj{"type": "string"}},
						"step_up": obj{
							"type":        "object",
							"description": "The authentication required to retry (RFC 9470), when error is insufficient_user_authentication.",
							"properties": obj{
								"acr_values": obj{"type": "string"},
								"max_age":    obj{"type": "integer"},
							},
						},
					},
				},
			},
			"responses": obj{
				"Error": obj{
					"description": "Error",
					"content":     obj{"application/json": obj{"schema": obj{"$ref": "#/components/schemas/Error"}}},
				},
			},
		},
	}
	if info.Server != "" {
		doc["servers"] = []obj{{"url": info.Server}}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func operation(op *manifest.Operation, audience, method string, visible func(string) bool) obj {
	o := obj{"operationId": op.Name}
	if op.Doc != "" {
		o["summary"] = op.Doc
	}
	var params []obj
	body := manifest.Schema{Type: "object"}
	for _, f := range op.Input.Fields {
		if !visible(f.Min) {
			continue
		}
		switch f.In {
		case "path", "query":
			params = append(params, obj{
				"name":     f.Name,
				"in":       f.In,
				"required": f.In == "path" || !f.Optional,
				"schema":   schema(f.Schema, visible, true),
			})
		case "body":
			body.Fields = append(body.Fields, f)
		}
	}
	if len(params) > 0 {
		o["parameters"] = params
	}
	if len(body.Fields) > 0 {
		o["requestBody"] = obj{
			"required": true,
			"content":  obj{"application/json": obj{"schema": schema(body, visible, true)}},
		}
	}
	errRef := obj{"$ref": "#/components/responses/Error"}
	responses := obj{
		"200": obj{
			"description": "OK",
			"content":     obj{"application/json": obj{"schema": schema(op.Output, visible, false)}},
		},
		"401": errRef,
		"403": errRef,
		"500": errRef,
		"503": errRef,
	}
	if len(op.Input.Fields) > 0 {
		responses["400"] = errRef
	}
	if _, ok := op.RateFor(audience); ok {
		responses["429"] = errRef
	}
	// ハンドラーが返す not_found や conflict など、操作ごとには分からない誤り。
	responses["default"] = errRef
	o["responses"] = responses
	if op.Anonymous {
		o["security"] = []obj{{}, {"bearer": []string{}}}
	} else {
		o["security"] = []obj{{"bearer": []string{}}}
	}
	if op.MinAAL != nil {
		o["x-min-aal"] = *op.MinAAL
	}
	if manifest.Idempotent(method) {
		o["x-idempotent"] = true
	}
	return o
}

// schema は型を JSON Schema にする。closed なら、知らないフィールドを断ると書く。
// 入力は断るので closed、出力は後からフィールドを足せるように閉じない（ADR 0016）。
func schema(s manifest.Schema, visible func(string) bool, closed bool) obj {
	o := obj{"type": s.Type}
	if s.Format != "" {
		o["format"] = s.Format
	}
	switch s.Type {
	case "array":
		if s.Items != nil {
			o["items"] = schema(*s.Items, visible, closed)
		}
	case "object":
		props := obj{}
		required := []string{}
		for _, f := range s.Fields {
			if !visible(f.Min) {
				continue
			}
			fs := schema(f.Schema, visible, closed)
			if f.Authz != "" {
				fs["description"] = manifest.WithheldNote
			}
			props[f.Name] = fs
			if !f.Optional && f.Authz == "" {
				required = append(required, f.Name)
			}
		}
		o["properties"] = props
		if closed {
			o["additionalProperties"] = false
		}
		if len(required) > 0 {
			o["required"] = required
		}
	}
	return o
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
