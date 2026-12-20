package relay

import (
	"errors"
	"net/http"
	"strings"

	dbmodel "github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
	"github.com/bestruirui/octopus/internal/redact"
	"github.com/bestruirui/octopus/internal/transformer/outbound"
	"github.com/looplj/axonhub/llm/httpclient"
)

func redactWireProtocolForChannelType(t outbound.OutboundType) redact.WireProtocol {
	switch t {
	case outbound.OutboundTypeOpenAIChat, outbound.OutboundTypeVolcengine:
		return redact.ProtocolChat
	case outbound.OutboundTypeOpenAIResponse, outbound.OutboundTypeCodex:
		return redact.ProtocolResponses
	case outbound.OutboundTypeAnthropic:
		return redact.ProtocolAnthropic
	case outbound.OutboundTypeGemini:
		return redact.ProtocolGemini
	default:
		return ""
	}
}

func (ra *relayAttempt) redactDecision() (enabled bool, opts redact.Options, injectNote bool) {
	if ra == nil || ra.channel == nil {
		return false, redact.Options{}, false
	}
	return op.RedactEffectiveOptions(ra.channel.RedactMode, ra.apiKeyRedactMode)
}

// Log mappings survive retries but are never used for client restoration.
type logRedactor struct {
	logVault *redact.Vault
	logOpts  redact.Options
}

func (l *logRedactor) maskLogText(s string) string {
	if l.logVault == nil || s == "" {
		return s
	}
	masked, _, _ := redact.MaskText(l.logVault, s, l.logOpts)
	return masked
}

func (l *logRedactor) maskLogErrors(entry *dbmodel.RelayLog) {
	if l.logVault == nil {
		return
	}
	entry.Error = l.maskLogText(entry.Error)
	for i := range entry.Attempts {
		a := &entry.Attempts[i]
		a.Msg = l.maskLogText(a.Msg)
	}
}

func buildLogRedaction(hits []redact.Hit, blocked bool) *dbmodel.RelayLogRedaction {
	if len(hits) == 0 && !blocked {
		return nil
	}
	summary := &dbmodel.RelayLogRedaction{
		Blocked: blocked,
		Hits:    make([]dbmodel.RelayLogRedactionHit, 0, len(hits)),
	}
	for _, h := range hits {
		c := max(1, h.Count)
		switch h.Action {
		case redact.ActionWarn:
			summary.WarnedCount += c
		case redact.ActionBlock:
			summary.Blocked = true
			summary.MaskedCount += c
		default:
			summary.MaskedCount += c
		}
		summary.Hits = append(summary.Hits, dbmodel.RelayLogRedactionHit{
			Kind:   h.Kind,
			Action: h.Action,
			Len:    h.Len,
			Count:  c,
		})
	}
	return summary
}

// applyOutboundRedaction masks wire.Body in place (fail-closed on panic or error)
// and updates metrics so logs never retain plaintext secrets from redacted attempts.
func (ra *relayAttempt) applyOutboundRedaction(wire *httpclient.Request, vault *redact.Vault, opts redact.Options, injectNote bool) (err error) {
	if wire == nil || len(wire.Body) == 0 {
		return nil
	}
	defer func() {
		if recover() != nil {
			err = redact.ErrRedactionFailed
		}
	}()

	// Image prompts are masked before the transformer encodes multipart files.
	if ra.internalRequest.Image != nil && (strings.HasPrefix(wire.ContentType, "multipart/") || strings.HasPrefix(wire.Headers.Get("Content-Type"), "multipart/")) {
		return nil
	}
	masked, hits, maskErr := redact.MaskJSON(vault, wire.Body, opts)
	_, blocked := redact.IsBlocked(maskErr)

	if ra.metrics != nil {
		if summary := buildLogRedaction(hits, blocked); summary != nil {
			if prev := ra.metrics.Redaction; prev != nil {
				summary.MaskedCount += prev.MaskedCount
				summary.WarnedCount += prev.WarnedCount
				summary.Hits = append(prev.Hits, summary.Hits...)
			}
			ra.metrics.Redaction = summary
		}
	}

	if maskErr != nil {
		return maskErr
	}

	if injectNote && vault.HasEntries() && ra.internalRequest.Image == nil {
		if proto := redactWireProtocolForChannelType(ra.channel.Type); proto != "" {
			masked = redact.InjectPlaceholderNote(proto, masked)
		}
	}
	wire.Body = masked
	return nil
}

func redactionHTTPStatus(err error) int {
	if _, ok := redact.IsBlocked(err); ok {
		return http.StatusBadRequest
	}
	if errors.Is(err, redact.ErrRedactionFailed) {
		return http.StatusServiceUnavailable
	}
	return 0
}
