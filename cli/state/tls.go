package state

import (
	"context"
	"time"
)

// The internal CA: HTTPS for the services, with our own certificates.

// TLSStepID names one step of the setup. A service host's step is
// TLSServicePrefix + its name.
type TLSStepID string

const (
	TLSNetwork TLSStepID = "network" // the network between the CA and the services
	TLSKeys    TLSStepID = "keys"    // the root and the intermediate
	TLSPublish TLSStepID = "publish" // the public certificates on GitHub
	TLSCA      TLSStepID = "ca"      // the CA container
	TLSNames   TLSStepID = "names"   // Headscale's domain

	TLSServicePrefix = "service:"
)

// TLSStep: one step of the setup, in the order they are done.
type TLSStep struct {
	ID    TLSStepID
	Title string
	Done  Tri
	// Note: what is there, or what is missing, in one sentence.
	Note string
	// Waits: a step before this one has to be done first.
	Waits bool
}

// TLSService: one service with HTTPS.
type TLSService struct {
	Host    string
	URL     string    // https://<name>.<domain>
	Expires time.Time // of the certificate it has, zero when unknown
}

type TLSSnapshot struct {
	At       time.Time
	Domain   string
	Steps    []TLSStep
	Services []TLSService
	// The root certificate. Fingerprint is empty until it is made.
	Fingerprint         string
	RootExpires         time.Time
	IntermediateExpires time.Time
	// RenewIntermediate: it should be replaced now.
	RenewIntermediate bool
	// Where devices download the root: CertURL in the form phones and
	// Windows open, PEMURL for Linux. Published: they are really there.
	CertURL   string
	PEMURL    string
	Published Tri
}

// TLSBackend is implemented by the backend in addition to Backend.
type TLSBackend interface {
	// TLS reads how far the setup is. The parts that need no login are
	// filled in even when it returns an error (a *LoginNeeded, for example).
	TLS(ctx context.Context) (TLSSnapshot, error)
	PlanTLS(ctx context.Context, step TLSStepID) (Plan, error)
	// PlanRenewIntermediate replaces the intermediate. Devices don't notice.
	PlanRenewIntermediate(ctx context.Context) (Plan, error)
}
