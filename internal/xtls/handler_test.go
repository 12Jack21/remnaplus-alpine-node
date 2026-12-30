package xtls

import (
	"context"
	"errors"
	"reflect"
	"testing"

	proxcommand "github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/protocol"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIsUserNotFound(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"not found code", status.Error(codes.NotFound, "user missing"), true},
		{"not found message", status.Error(codes.Unknown, "user not found in inbound"), true},
		{"other", status.Error(codes.Internal, "boom"), false},
		{"plain", errors.New("not exist"), false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isUserNotFound(tc.err); got != tc.want {
				t.Fatalf("isUserNotFound() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsUserExists(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"already exists", status.Error(codes.AlreadyExists, "user already exists"), true},
		{"duplicate", status.Error(codes.Unknown, "duplicate user email"), true},
		{"other", status.Error(codes.Internal, "boom"), false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isUserExists(tc.err); got != tc.want {
				t.Fatalf("isUserExists() = %v, want %v", got, tc.want)
			}
		})
	}
}

type lookupClient struct {
	proxcommand.HandlerServiceClient
	calls []string
	rows  []*protocol.User
	full  []*protocol.User
	err   error
}

func (c *lookupClient) GetInboundUsers(ctx context.Context, req *proxcommand.GetInboundUserRequest, _ ...grpc.CallOption) (*proxcommand.GetInboundUserResponse, error) {
	c.calls = append(c.calls, req.Tag+"/"+req.Email)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.err != nil {
		return nil, c.err
	}
	rows := c.rows
	if req.Email == "" {
		rows = c.full
	}
	return &proxcommand.GetInboundUserResponse{Users: rows}, nil
}

func TestGetInboundUsersSelector(t *testing.T) {
	hit := &protocol.User{Email: "alice", Level: 3}
	other := &protocol.User{Email: "Alice"}
	result := InboundUser{Username: "alice", Email: "alice", Level: 3}
	single := []string{"demo/alice"}
	rechecked := []string{"demo/alice", "demo/"}
	for _, tc := range []struct {
		name       string
		target     string
		rows, full []*protocol.User
		err        error
		want       []InboundUser
		calls      []string
	}{
		{"full", "", nil, []*protocol.User{other, hit}, nil, []InboundUser{{Username: "Alice", Email: "Alice"}, result}, []string{"demo/"}},
		{"hit", "alice", []*protocol.User{hit}, nil, nil, []InboundUser{result}, single},
		{"miss placeholder", "alice", []*protocol.User{{}}, nil, nil, []InboundUser{}, single},
		{"ignored selector", "alice", []*protocol.User{other, hit, {Email: "alice", Level: 7}}, nil, nil, []InboundUser{result, {Username: "alice", Email: "alice", Level: 7}}, single},
		{"ambiguous empty", "alice", nil, []*protocol.User{hit}, nil, []InboundUser{result}, rechecked},
		{"different case", "alice", []*protocol.User{other}, []*protocol.User{other}, nil, []InboundUser{}, rechecked},
		{"invalid row", "alice", []*protocol.User{nil}, []*protocol.User{nil}, nil, nil, rechecked},
		{"invalid placeholder", "alice", []*protocol.User{{Level: 1}}, []*protocol.User{hit}, nil, []InboundUser{result}, rechecked},
		{"unavailable", "alice", nil, nil, status.Error(codes.Unavailable, "offline"), nil, single},
		{"deadline", "alice", nil, nil, context.DeadlineExceeded, nil, single},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &lookupClient{rows: tc.rows, full: tc.full, err: tc.err}
			api := &HandlerAPI{client: client}
			got, res := api.GetInboundUsers(t.Context(), "demo", tc.target, true)
			if res.OK != (tc.want != nil) || !reflect.DeepEqual(got, tc.want) || !reflect.DeepEqual(client.calls, tc.calls) {
				t.Fatalf("users=%v result=%+v calls=%v", got, res, client.calls)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	api := &HandlerAPI{client: &lookupClient{}}
	if _, res := api.GetInboundUsers(ctx, "demo", "alice", true); res.OK {
		t.Fatal("cancelled lookup succeeded")
	}
}

func TestUnverifiedSelectorFiltersFullRead(t *testing.T) {
	client := &lookupClient{rows: []*protocol.User{{}}, full: []*protocol.User{{Email: "Alice"}, {Email: "alice"}}}
	api := &HandlerAPI{client: client}
	got, res := api.GetInboundUsers(t.Context(), "demo", "alice", false)
	if !res.OK || len(got) != 1 || got[0].Username != "alice" || !reflect.DeepEqual(client.calls, []string{"demo/"}) {
		t.Fatalf("incorrect conservative read: %v %+v %v", got, res, client.calls)
	}
}
