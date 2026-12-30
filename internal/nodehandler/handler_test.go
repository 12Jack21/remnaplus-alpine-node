package nodehandler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/12Jack21/remnaplus-alpine-node/internal/connections"
	"github.com/12Jack21/remnaplus-alpine-node/internal/nodehandler"
	"github.com/12Jack21/remnaplus-alpine-node/internal/xtls"
)

type stubProvider struct {
	inboundTags []string
}

func (s *stubProvider) AddInboundTag(tag string) {
	s.inboundTags = append(s.inboundTags, tag)
}
func (s *stubProvider) InboundTags() []string                    { return s.inboundTags }
func (s *stubProvider) AddUserToInboundHash(string, string)      {}
func (s *stubProvider) RemoveUserFromInboundHash(string, string) {}
func (s *stubProvider) GetUserIPList(context.Context, string, bool) ([]xtls.IPEntry, error) {
	return nil, nil
}
func (s *stubProvider) HandlerRemoveUser(context.Context, string, string) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (s *stubProvider) HandlerAddVlessUser(context.Context, string, string, string, string, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: false, Message: "boom"}
}
func (s *stubProvider) HandlerAddTrojanUser(context.Context, string, string, string, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (s *stubProvider) HandlerAddShadowsocksUser(context.Context, string, string, string, int, bool, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (s *stubProvider) HandlerAddShadowsocks2022User(context.Context, string, string, string, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (s *stubProvider) HandlerAddHysteriaUser(context.Context, string, string, string, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (s *stubProvider) HandlerGetInboundUsers(context.Context, string, string) ([]xtls.InboundUser, xtls.HandlerResult) {
	return nil, xtls.HandlerResult{OK: true}
}
func (s *stubProvider) HandlerGetInboundUsersCount(context.Context, string) (int64, xtls.HandlerResult) {
	return 0, xtls.HandlerResult{OK: true}
}

type partialRemovalProvider struct {
	successVlessProvider
	hashRemoves []string
}

func (p *partialRemovalProvider) HandlerRemoveUser(_ context.Context, tag, _ string) xtls.HandlerResult {
	if tag == "revoked" {
		return xtls.HandlerResult{OK: false, Message: "remove failed"}
	}
	return xtls.HandlerResult{OK: true}
}

func (p *partialRemovalProvider) RemoveUserFromInboundHash(tag, uuid string) {
	p.hashRemoves = append(p.hashRemoves, tag+":"+uuid)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func TestHandleAddUsersReportsAddFailure(t *testing.T) {
	t.Parallel()

	service := nodehandler.NewService(&stubProvider{}, connections.NewDropper(nil), nil)
	body := `{
		"affectedInboundTags":["in-1"],
		"users":[{
			"inboundData":[{"type":"vless","tag":"in-1","flow":""}],
			"userData":{"userId":"u1","hashUuid":"h1","vlessUuid":"uuid-1","trojanPassword":"","ssPassword":""}
		}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/node/handler/add-users", strings.NewReader(body))
	rec := httptest.NewRecorder()

	service.HandleAddUsers(rec, req, writeJSON)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp struct {
		Response struct {
			Success bool    `json:"success"`
			Error   *string `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Response.Success {
		t.Fatalf("success = true with failed add, error = %v", resp.Response.Error)
	}
}

func TestHandleAddUserReportsPartialRemovalFailure(t *testing.T) {
	t.Parallel()

	provider := &partialRemovalProvider{
		successVlessProvider: successVlessProvider{
			stubProvider: stubProvider{inboundTags: []string{"revoked"}},
		},
	}
	service := nodehandler.NewService(provider, connections.NewDropper(nil), nil)
	body := `{
		"data":[{"type":"vless","tag":"retained","username":"42","uuid":"new-uuid","flow":""}],
		"hashData":{"vlessUuid":"new-uuid","prevVlessUuid":"old-uuid"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/node/handler/add-user", strings.NewReader(body))
	rec := httptest.NewRecorder()

	service.HandleAddUser(rec, req, writeJSON)

	var resp struct {
		Response struct {
			Success bool    `json:"success"`
			Error   *string `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Response.Success || resp.Response.Error == nil || *resp.Response.Error != "remove failed" {
		t.Fatalf("expected cleanup failure response, got %#v", resp.Response)
	}
	if len(provider.hashRemoves) != 1 || provider.hashRemoves[0] != "retained:old-uuid" {
		t.Fatalf("only the failed cleanup must retain its hash, got %#v", provider.hashRemoves)
	}
}

func TestHandleAddUsersReportsPartialRemovalFailure(t *testing.T) {
	t.Parallel()

	provider := &partialRemovalProvider{
		successVlessProvider: successVlessProvider{
			stubProvider: stubProvider{inboundTags: []string{"revoked"}},
		},
	}
	service := nodehandler.NewService(provider, connections.NewDropper(nil), nil)
	body := `{
		"affectedInboundTags":["retained"],
		"users":[{
			"inboundData":[{"type":"vless","tag":"retained","flow":""}],
			"userData":{"userId":"42","hashUuid":"old-uuid","vlessUuid":"new-uuid","trojanPassword":"","ssPassword":""}
		}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/node/handler/add-users", strings.NewReader(body))
	rec := httptest.NewRecorder()

	service.HandleAddUsers(rec, req, writeJSON)

	var resp struct {
		Response struct {
			Success bool    `json:"success"`
			Error   *string `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Response.Success || resp.Response.Error == nil || *resp.Response.Error != "remove failed" {
		t.Fatalf("expected cleanup failure response, got %#v", resp.Response)
	}
}

type failingInboundProvider struct{}

func (failingInboundProvider) AddInboundTag(string)                     {}
func (failingInboundProvider) InboundTags() []string                    { return nil }
func (failingInboundProvider) AddUserToInboundHash(string, string)      {}
func (failingInboundProvider) RemoveUserFromInboundHash(string, string) {}
func (failingInboundProvider) GetUserIPList(context.Context, string, bool) ([]xtls.IPEntry, error) {
	return nil, nil
}
func (failingInboundProvider) HandlerRemoveUser(context.Context, string, string) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (failingInboundProvider) HandlerAddVlessUser(context.Context, string, string, string, string, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (failingInboundProvider) HandlerAddTrojanUser(context.Context, string, string, string, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (failingInboundProvider) HandlerAddShadowsocksUser(context.Context, string, string, string, int, bool, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (failingInboundProvider) HandlerAddShadowsocks2022User(context.Context, string, string, string, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (failingInboundProvider) HandlerAddHysteriaUser(context.Context, string, string, string, uint32) xtls.HandlerResult {
	return xtls.HandlerResult{OK: true}
}
func (failingInboundProvider) HandlerGetInboundUsers(context.Context, string, string) ([]xtls.InboundUser, xtls.HandlerResult) {
	return nil, xtls.HandlerResult{OK: true}
}
func (failingInboundProvider) HandlerGetInboundUsersCount(context.Context, string) (int64, xtls.HandlerResult) {
	return 0, xtls.HandlerResult{OK: false, Message: "xray is not online"}
}

func TestHandleGetInboundUsersCountGRPCFailure(t *testing.T) {
	t.Parallel()

	service := nodehandler.NewService(failingInboundProvider{}, connections.NewDropper(nil), nil)
	body := `{"tag":"in-1"}`
	req := httptest.NewRequest(http.MethodPost, "/node/handler/get-inbound-users-count", strings.NewReader(body))
	rec := httptest.NewRecorder()

	service.HandleGetInboundUsersCount(rec, req, writeJSON)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["errorCode"] != "A014" {
		t.Fatalf("errorCode = %v, want A014", resp["errorCode"])
	}
}

func TestHandleAddUserReportsFailureWhenAllFail(t *testing.T) {
	t.Parallel()

	service := nodehandler.NewService(&stubProvider{}, connections.NewDropper(nil), nil)
	body := `{
		"data":[{"type":"vless","tag":"in-1","username":"u1","uuid":"x","flow":""}],
		"hashData":{"vlessUuid":"uuid-1"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/node/handler/add-user", strings.NewReader(body))
	rec := httptest.NewRecorder()

	service.HandleAddUser(rec, req, writeJSON)

	var resp struct {
		Response struct {
			Success bool `json:"success"`
		} `json:"response"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Response.Success {
		t.Fatal("expected add-user failure when all operations fail")
	}
}

type lookupProvider struct {
	stubProvider
	tag, username string
}

func (p *lookupProvider) HandlerGetInboundUsers(_ context.Context, tag, username string) ([]xtls.InboundUser, xtls.HandlerResult) {
	p.tag, p.username = tag, username
	var users []xtls.InboundUser
	for _, name := range []string{"000001", "100000"} {
		if username == "" || username == name {
			users = append(users, xtls.InboundUser{Email: name, Username: name})
		}
	}
	return users, xtls.HandlerResult{OK: true}
}

func TestInboundUserLookup(t *testing.T) {
	boundary := strings.Repeat("🌐", 127) + "a"
	for _, tc := range []struct {
		name, body, username string
		status, bytes        int
	}{
		{"all", `{"tag":"demo"}`, "", 200, 103},
		{"hit", `{"tag":"demo","username":"000001"}`, "000001", 200, 64},
		{"miss", `{"tag":"demo","username":"absent"}`, "absent", 200, 26},
		{"255 UTF-16 units", `{"tag":"demo","username":"` + boundary + `"}`, boundary, 200, 26},
		{"256 UTF-16 units", `{"tag":"demo","username":"` + boundary + `x"}`, "", 400, 0},
		{"null", `{"tag":"demo","username":null}`, "", 400, 0},
		{"empty", `{"tag":"demo","username":""}`, "", 400, 0},
		{"number", `{"tag":"demo","username":123}`, "", 400, 0},
		{"missing tag", `{"username":"100000"}`, "", 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &lookupProvider{}
			service := nodehandler.NewService(p, nil, nil)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/node/handler/get-inbound-users", strings.NewReader(tc.body))
			service.HandleGetInboundUsers(rec, req, writeJSON)
			if rec.Code != tc.status {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if tc.status == http.StatusOK {
				if p.tag != "demo" || p.username != tc.username || rec.Body.Len() != tc.bytes {
					t.Fatalf("lookup=(%q,%q) body=%s", p.tag, p.username, rec.Body.String())
				}
			} else if p.tag != "" || p.username != "" {
				t.Fatal("invalid request reached provider")
			}
		})
	}
}
