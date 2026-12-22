package blueticks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// lossyServer acts once per key (every time without one) and loses the first
// lost answers: the request is handled, the reply never reaches the caller.
type lossyServer struct {
	lost    int
	created int
	keys    []string
	seen    map[string]bool
}

func (s *lossyServer) RoundTrip(r *http.Request) (*http.Response, error) {
	key := r.Header.Get("Idempotency-Key")
	s.keys = append(s.keys, key)
	if key == "" || !s.seen[key] {
		s.created++
	}
	s.seen[key] = true
	if len(s.keys) <= s.lost {
		return nil, errors.New("answer lost")
	}
	data := `{"id":"msg_1","to":"15550100001@c.us","type":"text","status":"pending","createdAt":"2026-04-22T10:00:00Z"}`
	if r.URL.Path == "/v1/campaigns" {
		data = campaignFixture("pending")
	}
	return stubResponse(r, http.StatusOK, `{"success":true,"data":`+data+`}`), nil
}

func newLossyClient(t *testing.T, lost int) (*Client, *lossyServer) {
	t.Helper()
	s := &lossyServer{lost: lost, seen: map[string]bool{}}
	return clientWith(t, s), s
}

func TestOneKeyPerCreate(t *testing.T) {
	const chat, at = "15550100001@c.us", "2030-01-01T00:00:00Z"
	const mediaURL = "https://example.test/a.png"
	options := []string{"a", "b"}
	ctx := context.Background()
	creates := map[string]func(*Client) error{
		"text send": func(c *Client) error {
			_, err := c.Messages.Send(ctx, chat, SendInChatParams{Type: "text", Text: "hi"})
			return err
		},
		"media send": func(c *Client) error {
			_, err := c.Messages.Send(ctx, chat, SendInChatParams{Type: "media", MediaURL: mediaURL})
			return err
		},
		"poll send": func(c *Client) error {
			_, err := c.Messages.Send(ctx, chat, SendInChatParams{Type: "poll", PollQuestion: "q", PollOptions: options})
			return err
		},
		"scheduled text": func(c *Client) error {
			_, err := c.ScheduledMessages.Create(ctx, chat, SendMessageParams{Type: "text", Text: "hi", SendAt: at})
			return err
		},
		"scheduled media": func(c *Client) error {
			_, err := c.ScheduledMessages.Create(ctx, chat, SendMessageParams{Type: "media", MediaURL: mediaURL, SendAt: at})
			return err
		},
		"scheduled poll": func(c *Client) error {
			_, err := c.ScheduledMessages.Create(ctx, chat, SendMessageParams{Type: "poll", PollQuestion: "q", PollOptions: options, SendAt: at})
			return err
		},
		"campaign": func(c *Client) error {
			_, err := c.Campaigns.Create(ctx, CreateCampaignParams{Name: "n", AudienceID: "aud_1", Text: "hi"})
			return err
		},
	}
	for name, create := range creates {
		name, create := name, create
		for _, lost := range []int{1, 2} {
			lost := lost
			t.Run(fmt.Sprintf("%s/answer lost %dx creates one", name, lost), func(t *testing.T) {
				t.Parallel()
				c, s := newLossyClient(t, lost)
				if err := create(c); err != nil {
					t.Fatal(err)
				}
				if len(s.keys) != lost+1 || s.created != 1 {
					t.Fatalf("attempts=%d created=%d keys=%v", len(s.keys), s.created, s.keys)
				}
				if !strings.HasPrefix(s.keys[0], "bt-auto-") || len(s.keys[0]) > 64 {
					t.Fatalf("unexpected key %q", s.keys[0])
				}
			})
		}
		t.Run(name+"/two separate calls create two", func(t *testing.T) {
			t.Parallel()
			c, s := newLossyClient(t, 0)
			for i := 0; i < 2; i++ {
				if err := create(c); err != nil {
					t.Fatal(err)
				}
			}
			if s.created != 2 {
				t.Fatalf("created=%d, want 2", s.created)
			}
		})
	}
}

func TestCallersKeyWinsOnEveryAttempt(t *testing.T) {
	t.Parallel()
	c, s := newLossyClient(t, 2)
	_, err := c.Messages.Send(context.Background(), "15550100001@c.us", SendInChatParams{Type: "text", Text: "hi", IdempotencyKey: "order-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.keys, ","); got != "order-1,order-1,order-1" {
		t.Fatalf("keys=%s", got)
	}
}

func TestAutomaticKeyDoesNotTurnOn5xxRetries(t *testing.T) {
	calls := 0
	c := clientWith(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return stubResponse(r, http.StatusServiceUnavailable, `{"error":{"code":"internal_error","message":"x"}}`), nil
	}))
	_, err := c.Messages.Send(context.Background(), "15550100001@c.us", SendInChatParams{Type: "text", Text: "hi"})
	if err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d, want an error after 1 call", err, calls)
	}
}

func TestReadsCarryNoKey(t *testing.T) {
	c, s := newLossyClient(t, 0)
	if _, err := c.Campaigns.Get(context.Background(), "cmp_1"); err != nil {
		t.Fatal(err)
	}
	if len(s.keys) != 1 || s.keys[0] != "" {
		t.Fatalf("keys=%q, want one empty", s.keys)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func stubResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}
}

func clientWith(t *testing.T, rt http.RoundTripper) *Client {
	t.Helper()
	c, err := NewClient(
		WithAPIKey("test_key"),
		WithBaseURL("https://example.test"),
		WithHTTPClient(&http.Client{Transport: rt}),
		WithMaxRetries(2),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}
