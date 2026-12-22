// Package prometheus finds past node problems in the metrics of
// kube-state-metrics.
package prometheus

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client asks a server with the HTTP API of Prometheus.
type Client struct {
	url    *url.URL
	header http.Header
	http   *http.Client
}

// NewClient checks that no login can leak. The authorization is the value of the
// HTTP header and can be empty.
func NewClient(address string, header http.Header, authorization string) (*Client, error) {
	u, err := url.Parse(address)
	switch {
	case err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https":
		// The address is not repeated here, it may hold a password.
		return nil, errors.New("the address of Prometheus must look like http://localhost:9090")
	case u.User != nil || header.Get("Authorization") != "":
		return nil, errors.New("other users of this computer can see a login in the URL: put it in a file and use -token-file")
	case authorization != "" && u.Scheme == "http" && u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback():
		return nil, errors.New("the token would cross the network in plain text, use an https address or kubectl port-forward")
	}
	if authorization != "" {
		header.Set("Authorization", authorization)
	}
	header.Set("Content-Type", "application/x-www-form-urlencoded")
	// A query changes nothing, so it can be sent again when the server or a proxy
	// has just closed the idle connection. Without a value the key isn't sent.
	header["Idempotency-Key"] = nil
	return &Client{url: u.JoinPath("api/v1/query_range"), header: header, http: &http.Client{
		Timeout: 5 * time.Minute,
		// It would take the headers along, and a POST can lose its body.
		CheckRedirect: func(r *http.Request, _ []*http.Request) error {
			return fmt.Errorf("the server redirects to %s://%s: use that address, or log in with -token-file", r.URL.Scheme, r.URL.Host)
		},
	}}, nil
}

// refusal is an answer that says no.
type refusal struct {
	code int
	text string
}

func (r *refusal) Error() string { return fmt.Sprintf("the server answered %d: %s", r.code, r.text) }

// tooMuch reports whether a shorter range may help. Prometheus uses these codes
// for too many samples and for a timeout.
func (r *refusal) tooMuch() bool {
	return r.code == http.StatusUnprocessableEntity || r.code == http.StatusServiceUnavailable
}

type series struct {
	Metric map[string]string
	Values []sample
}

type sample struct{ time, value float64 }

// UnmarshalJSON reads [1435781430.781,"1"].
func (s *sample) UnmarshalJSON(b []byte) error {
	t, v, _ := strings.Cut(strings.Trim(string(b), "[]"), ",")
	var err, err2 error
	s.time, err = strconv.ParseFloat(strings.TrimSpace(t), 64)
	s.value, err2 = strconv.ParseFloat(strings.Trim(v, "\" \n"), 64)
	return errors.Join(err, err2)
}

// queryRange works with Unix seconds. Both ends are included.
func (c *Client) queryRange(query string, start, end, step int) ([]series, error) {
	// The query lists nodes, so it can be too long for a GET.
	body := url.Values{"query": {query}, "start": {strconv.Itoa(start)}, "end": {strconv.Itoa(end)}, "step": {strconv.Itoa(step)}}
	req, err := http.NewRequest(http.MethodPost, c.url.String(), strings.NewReader(body.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header = c.header
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var answer struct {
		Status, Error string
		Warnings      []string
		Data          struct{ Result []series }
	}
	err = json.NewDecoder(resp.Body).Decode(&answer)
	switch {
	case resp.StatusCode != http.StatusOK:
		return nil, &refusal{resp.StatusCode, cmp.Or(answer.Error, "check the address and the login")}
	case err != nil:
		return nil, fmt.Errorf("the answer is cut off or does not come from Prometheus, check the address: %w", err)
	case len(answer.Warnings) > 0:
		// Thanos says so if a part of the data is missing.
		return nil, fmt.Errorf("the answer may be incomplete: %s", strings.Join(answer.Warnings, "; "))
	case answer.Status != "success":
		return nil, errors.New("the answer does not come from Prometheus, check the address")
	}
	return answer.Data.Result, nil
}
