package odoorpc

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Kind classifies an Odoo failure.
type Kind int

const (
	Other      Kind = iota
	Auth            // bad or missing API key
	Access          // Odoo access rights or record rules refused the call
	Missing         // the record does not exist or was deleted
	Validation      // Odoo refused the values (UserError, ValidationError)
	TooLarge        // the response exceeded the configured limit
)

// Error is an Odoo failure. Message is Odoo's own message; it never contains
// request data.
type Error struct {
	Kind    Kind
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "odoo: request failed"
	}
	return "odoo: " + e.Message
}

// KindOf returns err's Kind, or Other when err is not an *Error.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return Other
}

func kindOf(name string) Kind {
	switch {
	case strings.HasSuffix(name, ".AccessDenied"):
		return Auth
	case strings.HasSuffix(name, ".AccessError"):
		return Access
	case strings.HasSuffix(name, ".MissingError"):
		return Missing
	case strings.HasSuffix(name, ".UserError"), strings.HasSuffix(name, ".ValidationError"):
		return Validation
	}
	return Other
}

func statusError(status int, name, message string) error {
	kind := kindOf(name)
	if kind == Other {
		switch status {
		case http.StatusUnauthorized:
			kind = Auth
		case http.StatusForbidden:
			kind = Access
		case http.StatusNotFound:
			kind = Missing
		}
	}
	if message == "" {
		message = fmt.Sprintf("HTTP %d", status)
	}
	return &Error{Kind: kind, Message: message}
}
