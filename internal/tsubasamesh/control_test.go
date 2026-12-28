package tsubasamesh

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	anchorID     = "62778572c4bb65e0"
	guestID      = "165fb95496d86cf7"
	invitationID = "aaaa1111bbbb2222"
)

const (
	anchorRow    = `{"id":"62778572c4bb65e0","name":"anchor","can":"relay,open,admit","inside":"10.135.103.239","rank":1,"by":"","guest":false,"behind":[],"only":null}`
	relayRow     = `{"id":"e9e01dc20119556f","name":"limited","can":"relay","inside":"10.53.68.22","rank":3,"by":"anchor","guest":false,"behind":[],"only":null}`
	guestRow     = `{"id":"165fb95496d86cf7","name":"guest","can":"","inside":"10.198.110.146","rank":5,"by":"anchor","guest":true,"behind":[],"only":[{"of":"anchor","what":":18080"}]}`
	tombstoneRow = `{"id":"165fb95496d86cf7","name":"guest","can":"out","inside":"","rank":5,"by":"anchor","guest":false,"behind":[],"only":null}`
)

// All row shapes come from the two verified local .33/.43 fixture logs; synthetic
// test credentials are not usable secrets. No upstream implementation copied.
func fixture(digest, nodes, pending string) []byte {
	return []byte(fmt.Sprintf(`{"self":"%s","digest":"%s","nodes":[%s],"invitations":[%s]}`, anchorID, digest, nodes, pending))
}

func TestManagedMap(t *testing.T) {
	base := fixture("aaaaaaaaaaaaaaaa", anchorRow+","+relayRow+","+guestRow, "")
	m, e := decodeMap(base)
	if e != nil || m.validate(anchorID, map[int]bool{18080: true}) != nil || len(m.Nodes) != 3 || !m.Nodes[2].Active || m.Nodes[2].SharedTCPPort != 18080 {
		t.Fatalf("valid map failed: %v", e)
	}
	for _, change := range [][2]string{
		{"relay,open,admit", "relay,open,admit,exit"},
		{`"can":"relay"`, `"can":"relay,admit"`},
		{`"name":"limited"`, `"name":"165fb95496d86cf7"`},
		{`"behind":[]`, `"behind":["10.0.0.0/8"]`},
		{`"what":":18080"`, `"what":"*"`},
		{`"what":":18080"`, `"what":":18081"`},
		{`"inside":"10.198.110.146"`, `"inside":""`},
		{`"by":"anchor"`, `"by":"other"`},
		{`"name":"guest"`, `"name":"guest","name":"other"`},
	} {
		raw := []byte(strings.Replace(string(base), change[0], change[1], 1))
		got, e := decodeMap(raw)
		if e == nil && got.validate(anchorID, map[int]bool{18080: true}) == nil {
			t.Fatalf("unsafe map accepted: %s", change[1])
		}
	}
	m, e = decodeMap(fixture("bbbbbbbbbbbbbbbb", anchorRow+","+relayRow+","+tombstoneRow, ""))
	if e != nil || m.validate(anchorID, map[int]bool{18080: true}) != nil || !m.Nodes[2].Revoked || m.Nodes[2].Active {
		t.Fatal("valid tombstone rejected")
	}
}

func TestTypedMeshInvitation(t *testing.T) {
	for _, guest := range []bool{false, true} {
		t.Run(fmt.Sprint(guest), func(t *testing.T) {
			role, rights, prefix, grants, port := "relay", "relay", "tsubasa-join:", "null", 0
			if guest {
				role, rights, prefix, grants, port = "guest", "", "tsubasa-share:", `[{"of":"anchor","what":":18080"}]`, 18080
			}
			pending := fmt.Sprintf(`{"id":"%s","can":"%s","guest":%t,"until":"%s","only":%s}`, invitationID, rights, guest, time.Now().Add(23*time.Hour).UTC().Format(time.RFC3339), grants)
			line := prefix + base64.RawURLEncoding.EncodeToString(make([]byte, 100))
			c := &Control{expected: anchorID, allowed: map[int]bool{18080: true}}
			calls, posts := 0, 0
			c.request = func(_ context.Context, method string, body any) ([]byte, error) {
				calls++
				if method == http.MethodGet {
					if posts == 0 {
						return fixture("aaaaaaaaaaaaaaaa", anchorRow, ""), nil
					}
					return fixture("bbbbbbbbbbbbbbbb", anchorRow, pending), nil
				}
				posts++
				a := body.(ask)
				if guest {
					if a.Do != "share" || len(a.Only) != 1 || a.Only[0].Of != anchorID || a.Only[0].What != ":18080" {
						t.Fatal("wrong scoped share")
					}
				} else if a.Do != "invite" || a.Can != "relay" || len(a.Only) != 0 {
					t.Fatal("wrong relay rights")
				}
				return json.Marshal(map[string]string{"Line": line})
			}
			var result Invitation
			var e error
			if guest {
				result, e = c.ShareTCP(context.Background(), port)
			} else {
				result, e = c.InviteRelay(context.Background())
			}
			if e != nil || result.Line != line || result.Role != role || result.ID != invitationID || posts != 1 || calls != 3 {
				t.Fatalf("invitation failed: %v", e)
			}
			if strings.Contains(fmt.Sprintf("%v %#v", result, result), line) {
				t.Fatal("token formatter disclosed")
			}
			if _, e = c.InviteRelay(context.Background()); !errors.Is(e, ErrPendingInvitation) || posts != 1 {
				t.Fatal("second invitation not blocked")
			}
		})
	}
}

func TestTypedMeshNoRetryAndExactRevoke(t *testing.T) {
	c := &Control{expected: anchorID, allowed: map[int]bool{18080: true}}
	posts := 0
	c.request = func(_ context.Context, method string, body any) ([]byte, error) {
		if method == http.MethodGet {
			return fixture("aaaaaaaaaaaaaaaa", anchorRow+","+guestRow, ""), nil
		}
		posts++
		return nil, errors.New("timeout after request")
	}
	if _, e := c.ShareTCP(context.Background(), 18081); e == nil || posts != 0 {
		t.Fatal("unapproved service")
	}
	if _, e := c.InviteRelay(context.Background()); !errors.Is(e, ErrMutationUncertain) {
		t.Fatal("ambiguous failure not surfaced")
	}
	if _, e := c.InviteRelay(context.Background()); !errors.Is(e, ErrMutationUncertain) || posts != 1 {
		t.Fatal("ambiguous mutation retried")
	}
	c = &Control{expected: anchorID, allowed: map[int]bool{18080: true}}
	posts = 0
	c.request = func(_ context.Context, method string, body any) ([]byte, error) {
		if method == http.MethodGet {
			if posts == 0 {
				return fixture("aaaaaaaaaaaaaaaa", anchorRow+","+guestRow, ""), nil
			}
			return fixture("bbbbbbbbbbbbbbbb", anchorRow+","+tombstoneRow, ""), nil
		}
		posts++
		a := body.(ask)
		if a.Do != "out" || a.Who != guestID {
			t.Fatal("wrong revoke target")
		}
		return []byte("{}"), nil
	}
	for _, id := range []string{"guest", anchorID, "ffffffffffffffff"} {
		if e := c.Revoke(context.Background(), id); e == nil || posts != 0 {
			t.Fatal("unsafe revoke")
		}
	}
	if e := c.Revoke(context.Background(), guestID); e != nil || posts != 1 {
		t.Fatalf("exact revoke failed: %v", e)
	}
}
