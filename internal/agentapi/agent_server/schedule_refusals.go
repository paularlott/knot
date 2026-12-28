package agent_server

import "github.com/paularlott/knot/internal/service"

// scheduledStartRefusals is the schedule's memory of refused starts
// (service.IsStartRefused), so the schedule doesn't try them again every
// minute: a refusal holds until the template, the space, the template
// variables or, for a space in a stack, a stack sibling change.
var scheduledStartRefusals service.StartRefusals

// scheduledStartsRuled holds the spaces a rule keeps the schedule check from
// starting for now (service.StartRuleError), to log it once.
var scheduledStartsRuled service.StartRefusals
