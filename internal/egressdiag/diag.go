package egressdiag

import (
	"regexp"
	"slices"
	"strings"
)

const (
	EventClose    = "egress_close"
	EventRetained = "retained_egress_close"

	PhaseRequest           = "request"
	PhasePolicy            = "policy"
	PhaseResolve           = "resolve"
	PhaseDial              = "dial"
	PhaseUpstreamHandshake = "upstream_handshake"
	PhaseResponse          = "response"
	PhaseRelay             = "relay"

	ReasonEOF         = "eof"
	ReasonIdleTimeout = "idle_timeout"
	ReasonError       = "error"

	DirClient = "client"
	DirServer = "server"
	DirBoth   = "both"

	ErrTimeout           = "TimeoutError"
	ErrConnectionReset   = "ConnectionResetError"
	ErrConnectionRefused = "ConnectionRefusedError"
	ErrBrokenPipe        = "BrokenPipeError"
	ErrEOF               = "EOFError"
	ErrDNS               = "DNSError"
	ErrTLS               = "TLSError"
	ErrUpstreamHTTP      = "UpstreamHTTPError"
	ErrProtocol          = "ProtocolError"
	ErrPolicy            = "PolicyError"
	ErrOS                = "OSError"
	ErrValue             = "ValueError"
)

// CloseRecord is the bounded, credential-free JSON record emitted by ci-helper egress.
type CloseRecord struct {
	Event               string   `json:"event"`
	Hostname            *string  `json:"hostname"`
	PeerIP              *string  `json:"peer_ip"`
	Port                *int     `json:"port"`
	Phase               string   `json:"phase"`
	ErrorType           *string  `json:"error_type"`
	CloseReason         string   `json:"close_reason"`
	CloseDirection      string   `json:"close_direction"`
	BytesClientToServer int64    `json:"bytes_client_to_server"`
	BytesServerToClient int64    `json:"bytes_server_to_client"`
	EOFDirections       []string `json:"eof_directions"`
	DurationSeconds     float64  `json:"duration_seconds"`
	LastIOSeconds       float64  `json:"last_io_seconds"`
}

var (
	dnsLabelPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	validPhases     = []string{PhaseRequest, PhasePolicy, PhaseResolve, PhaseDial, PhaseUpstreamHandshake, PhaseResponse, PhaseRelay}
	validReasons    = []string{ReasonEOF, ReasonIdleTimeout, ReasonError}
	validDirections = []string{DirClient, DirServer, DirBoth}
	validErrorTypes = map[string]struct{}{
		"": {}, ErrTimeout: {}, ErrConnectionReset: {}, ErrConnectionRefused: {},
		ErrBrokenPipe: {}, ErrEOF: {}, ErrDNS: {}, ErrTLS: {}, ErrUpstreamHTTP: {},
		ErrProtocol: {}, ErrPolicy: {}, ErrOS: {}, ErrValue: {},
		// Legacy Python helper error names kept for rolling compatibility.
		"UnicodeDecodeError": {}, "UnicodeEncodeError": {}, "gaierror": {}, "URLError": {}, "HTTPError": {},
	}
)

// ValidHostname returns true if host uses ASCII DNS-label syntax (labels <=63, total <=253).
func ValidHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" {
		return false
	}
	for _, label := range strings.Split(trimmed, ".") {
		if !dnsLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}

func ValidPhase(phase string) bool        { return slices.Contains(validPhases, phase) }
func ValidCloseReason(reason string) bool { return slices.Contains(validReasons, reason) }
func ValidCloseDirection(dir string) bool { return slices.Contains(validDirections, dir) }
func ValidEOFDirection(dir string) bool   { return dir == DirClient || dir == DirServer }
func ValidErrorType(errType string) bool  { _, ok := validErrorTypes[errType]; return ok }
