package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type httpError struct {
	method string
	path   string
	status int
	body   []byte
}

func (e *httpError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.method, e.path, e.status, strings.TrimSpace(string(e.body)))
}

func (s *session) callBootstrapMutation(method, path string, body any) error {
	err := s.call(method, path, body, idempotency(), nil)
	var response *httpError
	if errors.As(err, &response) && response.status == http.StatusPreconditionRequired {
		return fmt.Errorf("%s %s requires human verification (HTTP 428); run bootstrap on the private loopback fixture before configuring a verification provider for its host", method, path)
	}
	return err
}
