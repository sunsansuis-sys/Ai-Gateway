package payment

import "errors"

// ErrRefundNotFound is reserved for an authoritative lookup of the exact
// attempt. Transport/permission errors, truncated lists and ambiguous legacy
// records must never be converted to this sentinel.
var ErrRefundNotFound = errors.New("exact refund attempt not found")
var ErrRefundIdentityMismatch = errors.New("refund identity does not match attempt")
var ErrRefundQueryInconclusive = errors.New("refund identity could not be established; verify manually")
