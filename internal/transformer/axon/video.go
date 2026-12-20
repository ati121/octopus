package axon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"unicode/utf8"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// VideoInput keeps provider fields alongside the AxonHub view. The pinned
// OpenAI transformer accepts only one image and emits a subset of the fields.
type VideoInput struct {
	Native *llm.Request
	fields map[string]json.RawMessage
	parts  []videoPart
}

type videoPart struct {
	name   string
	header textproto.MIMEHeader
	file   []byte
}

func ParseVideo(ctx context.Context, contentType string, body []byte) (*VideoInput, error) {
	if contentType == "" {
		contentType = "application/json"
	}
	media, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	v := &VideoInput{}
	switch media {
	case "application/json":
		if err := json.Unmarshal(body, &v.fields); err != nil {
			return nil, err
		}
	case "multipart/form-data":
		if err := v.parseParts(multipart.NewReader(bytes.NewReader(body), params["boundary"])); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("unsupported video content type")
	}

	// Parse the common routing fields without coercing provider-specific types
	// (e.g. numeric seconds, array input_reference or structured extra_body).
	common := map[string]json.RawMessage{"model": v.fields["model"], "prompt": v.fields["prompt"]}
	if content := v.fields["content"]; len(content) > 0 && len(v.fields["prompt"]) == 0 {
		if len(v.parts) != 0 {
			var value string
			if err := json.Unmarshal(content, &value); err != nil {
				return nil, err
			}
			content = []byte(value)
		}
		common["content"] = content
	}
	core, err := json.Marshal(common)
	if err != nil {
		return nil, err
	}
	v.Native, err = openai.NewVideoInboundTransformer().TransformRequest(ctx, &httpclient.Request{Method: http.MethodPost, Body: core})
	if err != nil {
		return nil, err
	}
	for _, part := range v.Native.Video.Content {
		if part.Type == "text" && strings.TrimSpace(part.Text) != "" {
			return v, nil
		}
	}
	return nil, errors.New("video prompt is required")
}

func (v *VideoInput) parseParts(r *multipart.Reader) error {
	values := make(map[string][]string)
	for {
		p, err := r.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := p.FormName()
		if name == "" || len(v.parts) >= 1000 {
			return errors.New("invalid video multipart fields")
		}
		data, err := io.ReadAll(p) // entire request already bounded by the relay
		if err != nil {
			return err
		}
		part := videoPart{name: name, header: p.Header}
		if p.FileName() != "" {
			if name == "model" || name == "prompt" || len(data) == 0 {
				return errors.New("invalid video file part")
			}
			part.file = data
		} else {
			if !utf8.Valid(data) {
				return errors.New("invalid video text part")
			}
			values[name] = append(values[name], string(data))
		}
		v.parts = append(v.parts, part)
	}
	v.fields = make(map[string]json.RawMessage, len(values))
	for name, list := range values {
		if len(list) == 1 {
			v.fields[name], _ = json.Marshal(list[0])
		} else {
			v.fields[name], _ = json.Marshal(list)
		}
	}
	return nil
}

// CreateRequest leaves the text fields as JSON until overrides and redaction
// have run. File bytes never go through the JSON or redaction engines.
func (v *VideoInput) CreateRequest(ctx context.Context, out transformer.Outbound, model string) (*httpclient.Request, error) {
	request := *v.Native
	request.Model = model
	wire, err := out.TransformRequest(ctx, &request)
	if err != nil {
		return nil, err
	}
	v.fields["model"], _ = json.Marshal(model)
	wire.Body, err = json.Marshal(v.fields)
	return wire, err
}

func (v *VideoInput) EncodeMultipart(wire *httpclient.Request) error {
	if len(v.parts) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire.Body, &fields); err != nil {
		return err
	}
	values := make(map[string][]string, len(fields))
	for name, raw := range fields {
		var list []string
		var value string
		switch {
		case raw[0] == '"' && json.Unmarshal(raw, &value) == nil:
			values[name] = []string{value}
		case len(v.fields[name]) > 0 && v.fields[name][0] == '[' && json.Unmarshal(raw, &list) == nil:
			values[name] = list
		default:
			values[name] = []string{string(raw)}
		}
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range v.parts {
		data := p.file
		if data == nil {
			list := values[p.name]
			if len(list) == 0 {
				continue
			}
			data, values[p.name] = []byte(list[0]), list[1:]
		}
		p.header.Del("Content-Length")
		part, err := w.CreatePart(p.header)
		if err != nil {
			return err
		}
		if _, err := part.Write(data); err != nil {
			return err
		}
	}
	// Additional fields inserted by a model or channel override.
	for name, list := range values {
		for _, value := range list {
			if err := w.WriteField(name, value); err != nil {
				return err
			}
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	wire.Body, wire.ContentType = buf.Bytes(), w.FormDataContentType()
	wire.Headers.Set("Content-Type", wire.ContentType)
	return nil
}
