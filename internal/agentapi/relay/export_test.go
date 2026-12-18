package relay

// closeAgentListeners stops listening.
func closeAgentListeners() {
	agentListenersMu.Lock()
	defer agentListenersMu.Unlock()
	for path, al := range agentListeners {
		close(al.stop)
		al.l.Close()
		<-al.done
		delete(agentListeners, path)
	}
}

// Active returns the space ids whose sockets are being dialled.
func (w *ReverseWatcher) Active() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.active))
	for id := range w.active {
		out = append(out, id)
	}
	return out
}
