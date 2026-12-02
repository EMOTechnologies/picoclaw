package webhook

// turnUsageTracker combines the "turn_usage" payloads seen during one webhook
// job into the job's total usage.
//
// One turn can send its usage on several messages with growing totals, so the
// latest value per turn_id wins. Different turns in the same job (for example
// the reply and the follow-up turn that delivers an async sub-agent's result)
// are summed. Payloads without a turn_id count as one turn.
type turnUsageTracker struct {
	order  []string
	byTurn map[string]map[string]any
}

// observe records the payload's turn_usage, if any, and reports whether it had one.
func (t *turnUsageTracker) observe(payload map[string]any) bool {
	usage := turnUsageFromPayload(payload)
	if usage == nil {
		return false
	}
	turnID, _ := usage["turn_id"].(string)
	if t.byTurn == nil {
		t.byTurn = make(map[string]map[string]any)
	}
	if _, seen := t.byTurn[turnID]; !seen {
		t.order = append(t.order, turnID)
	}
	t.byTurn[turnID] = usage
	return true
}

// total returns the job's usage summed over turns, or nil if none was seen.
func (t *turnUsageTracker) total() map[string]any {
	if len(t.order) == 0 {
		return nil
	}
	var input, output, total, calls, unmetered int
	var model string
	var incomplete bool
	byModel := map[string]map[string]int{}
	for _, turnID := range t.order {
		u := t.byTurn[turnID]
		input += intField(u, "input_tokens")
		output += intField(u, "output_tokens")
		total += intField(u, "total_tokens")
		calls += intField(u, "calls")
		unmetered += intField(u, "unmetered_calls")
		if m, _ := u["model"].(string); m != "" {
			model = m
		}
		if inc, _ := u["incomplete"].(bool); inc {
			incomplete = true
		}
		models, _ := u["by_model"].(map[string]any)
		for name, raw := range models {
			mu, _ := raw.(map[string]any)
			acc := byModel[name]
			if acc == nil {
				acc = map[string]int{}
				byModel[name] = acc
			}
			for _, key := range []string{"calls", "input_tokens", "output_tokens", "total_tokens"} {
				acc[key] += intField(mu, key)
			}
		}
	}

	out := map[string]any{
		"input_tokens":  input,
		"output_tokens": output,
		"total_tokens":  total,
		"calls":         calls,
	}
	if model != "" {
		out["model"] = model
	}
	if len(byModel) > 0 {
		out["by_model"] = byModel
	}
	if unmetered > 0 {
		out["unmetered_calls"] = unmetered
	}
	if incomplete || unmetered > 0 {
		out["incomplete"] = true
	}
	return out
}

func turnUsageFromPayload(payload map[string]any) map[string]any {
	usage, _ := payload["turn_usage"].(map[string]any)
	if len(usage) == 0 {
		return nil
	}
	return usage
}

func intField(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}
