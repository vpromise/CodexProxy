package chat_completions

type pendingToolCall struct {
	callID       string
	sourceCallID string
	callType     string
	consumed     bool
}

type pendingToolHistory struct {
	batch []*pendingToolCall
	// Both the caller ID and its shortened wire ID resolve to the same call.
	// A nil entry marks an ID reused before its earlier result arrived.
	explicit map[string]*pendingToolCall
}

func (h *pendingToolHistory) invalidate(id string) {
	if previous := h.explicit[id]; previous != nil {
		h.explicit[previous.sourceCallID] = nil
		h.explicit[previous.callID] = nil
	}
}

func (h *pendingToolHistory) add(call *pendingToolCall) {
	h.batch = append(h.batch, call)
	if call.sourceCallID == "" {
		return
	}
	if h.explicit == nil {
		h.explicit = make(map[string]*pendingToolCall)
	}
	_, sourceUsed := h.explicit[call.sourceCallID]
	_, wireUsed := h.explicit[call.callID]
	if sourceUsed || wireUsed {
		h.invalidate(call.sourceCallID)
		h.invalidate(call.callID)
		h.explicit[call.sourceCallID] = nil
		h.explicit[call.callID] = nil
		return
	}
	h.explicit[call.sourceCallID] = call
	h.explicit[call.callID] = call
}

func (h *pendingToolHistory) take(id string) *pendingToolCall {
	// Current-batch matches take precedence for reused, absent and generated IDs.
	var found *pendingToolCall
	for _, call := range h.batch {
		if !call.consumed && (id == "" || id == call.sourceCallID || id == call.callID) {
			found = call
			break
		}
	}
	if found == nil {
		found = h.explicit[id]
	}
	if found == nil {
		return nil
	}
	found.consumed = true
	if h.explicit[found.sourceCallID] == found {
		delete(h.explicit, found.sourceCallID)
	}
	if h.explicit[found.callID] == found {
		delete(h.explicit, found.callID)
	}
	return found
}
