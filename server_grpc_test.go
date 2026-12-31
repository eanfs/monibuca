package m7s

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	_ "github.com/ncruces/go-sqlite3/embed"
	"github.com/ncruces/go-sqlite3/gormlite"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"gorm.io/gorm"
	"m7s.live/v5/pb"
	pkg "m7s.live/v5/pkg"
	"m7s.live/v5/pkg/auth"
	"m7s.live/v5/pkg/db"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
)

func withUserInfoTestJWTSecret(t *testing.T) {
	t.Helper()
	auth.SetSecretKey(auth.DefaultSecretKey)
	t.Cleanup(func() { auth.SetSecretKey(auth.DefaultSecretKey) })
}

// newUserInfoTestServer 造一个开启登录、带 in-memory sqlite 与测试用户的 Server。
func newUserInfoTestServer(t *testing.T) *Server {
	t.Helper()
	gdb, err := gorm.Open(gormlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	sqlDB.SetMaxOpenConns(1) // :memory: 每连接独立库，限单连接以共享同一库
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := gdb.AutoMigrate(&db.User{}); err != nil {
		t.Fatalf("migrate user: %v", err)
	}
	if err := gdb.Create(&db.User{Username: "xdeadmin", Password: "test-password", Role: "admin"}).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	s := &Server{}
	s.DB = gdb
	s.ServerConfig.Admin.EnableLogin = true
	return s
}

// newUserInfoGateway 复现生产链路：HTTP /api/auth/userinfo -> grpc-gateway ->
// 带 AuthInterceptor 的 gRPC 服务端 -> Server.GetUserInfo。
func newUserInfoGateway(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer(grpc.ChainUnaryInterceptor(s.AuthInterceptor()))
	pb.RegisterAuthServer(gs, s)
	go func() { _ = gs.Serve(lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		gs.Stop()
		_ = lis.Close()
		t.Fatalf("dial grpc: %v", err)
	}
	mux := runtime.NewServeMux()
	if err := pb.RegisterAuthHandler(context.Background(), mux, conn); err != nil {
		_ = conn.Close()
		gs.Stop()
		_ = lis.Close()
		t.Fatalf("register auth handler: %v", err)
	}
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		ts.Close()
		_ = conn.Close()
		gs.Stop()
		_ = lis.Close()
	})
	return ts
}

type userInfoHTTPResponse struct {
	Code    int32  `json:"code"`
	Message string `json:"message"`
	Data    *struct {
		Username string `json:"username"`
	} `json:"data"`
}

func requestUserInfoHTTP(t *testing.T, target, authorization string) (int, userInfoHTTPResponse) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET userinfo: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var out userInfoHTTPResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode response (status=%d body=%s): %v", resp.StatusCode, body, err)
	}
	return resp.StatusCode, out
}

// 回归钉：前端只发 Authorization: Bearer <JWT>（无 ?token=）时
// GET /api/auth/userinfo 必须 200 且返回用户信息，而不是 500 invalid credentials。
func TestGetUserInfoWithAuthorizationHeaderOnly(t *testing.T) {
	withUserInfoTestJWTSecret(t)
	s := newUserInfoTestServer(t)
	ts := newUserInfoGateway(t, s)
	token, err := auth.GenerateToken("xdeadmin")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	status, got := requestUserInfoHTTP(t, ts.URL+"/api/auth/userinfo", "Bearer "+token)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %+v)", status, got)
	}
	if got.Code != 0 {
		t.Fatalf("code = %d, want 0 (message: %q)", got.Code, got.Message)
	}
	if got.Data == nil || got.Data.Username != "xdeadmin" {
		t.Fatalf("data = %+v, want username xdeadmin", got.Data)
	}
}

// 兼容旧调用：显式传 ?token=<JWT> 仍可用，且直接调用 GetUserInfo 传 req.Token
// （不依赖 ctx claims）也应走 ValidateToken 通过。
func TestGetUserInfoWithExplicitToken(t *testing.T) {
	withUserInfoTestJWTSecret(t)
	s := newUserInfoTestServer(t)
	token, err := auth.GenerateToken("xdeadmin")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	t.Run("query token through gateway", func(t *testing.T) {
		ts := newUserInfoGateway(t, s)
		status, got := requestUserInfoHTTP(t, ts.URL+"/api/auth/userinfo?token="+url.QueryEscape(token), "Bearer "+token)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %+v)", status, got)
		}
		if got.Code != 0 || got.Data == nil || got.Data.Username != "xdeadmin" {
			t.Fatalf("unexpected response: %+v", got)
		}
	})

	t.Run("request token field without ctx claims", func(t *testing.T) {
		res, err := s.GetUserInfo(context.Background(), &pb.UserInfoRequest{Token: token})
		if err != nil {
			t.Fatalf("GetUserInfo: %v", err)
		}
		if res.Code != 0 || res.Data == nil || res.Data.Username != "xdeadmin" {
			t.Fatalf("unexpected response: %+v", res)
		}
	})
}

// 直接覆盖回退逻辑：req.Token 为空时使用 AuthInterceptor 写入 ctx 的 claims。
func TestGetUserInfoUsesContextClaims(t *testing.T) {
	withUserInfoTestJWTSecret(t)
	s := newUserInfoTestServer(t)
	ctx := context.WithValue(context.Background(), ctxKeyClaims, &auth.JWTClaims{Username: "xdeadmin"})
	res, err := s.GetUserInfo(ctx, &pb.UserInfoRequest{})
	if err != nil {
		t.Fatalf("GetUserInfo: %v", err)
	}
	if res.Code != 0 || res.Data == nil || res.Data.Username != "xdeadmin" {
		t.Fatalf("unexpected response: %+v", res)
	}
}

func TestGetUserInfoRejectsInvalidCredentials(t *testing.T) {
	withUserInfoTestJWTSecret(t)
	s := newUserInfoTestServer(t)

	now := time.Now()
	expiredToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   "xdeadmin",
		ExpiresAt: jwt.NewNumericDate(now.Add(-time.Hour)),
		IssuedAt:  jwt.NewNumericDate(now.Add(-2 * time.Hour)),
		NotBefore: jwt.NewNumericDate(now.Add(-2 * time.Hour)),
	}).SignedString([]byte(auth.DefaultSecretKey))
	if err != nil {
		t.Fatalf("sign expired token: %v", err)
	}

	cases := []struct {
		name string
		ctx  context.Context
		req  *pb.UserInfoRequest
	}{
		{name: "no token and no claims", ctx: context.Background(), req: &pb.UserInfoRequest{}},
		{name: "invalid explicit token", ctx: context.Background(), req: &pb.UserInfoRequest{Token: "not-a-jwt"}},
		{name: "expired explicit token", ctx: context.Background(), req: &pb.UserInfoRequest{Token: expiredToken}},
		{
			name: "claims with empty username",
			ctx:  context.WithValue(context.Background(), ctxKeyClaims, &auth.JWTClaims{}),
			req:  &pb.UserInfoRequest{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.GetUserInfo(tc.ctx, tc.req)
			if !errors.Is(err, pkg.ErrInvalidCredentials) {
				t.Fatalf("err = %v, want ErrInvalidCredentials", err)
			}
		})
	}

	// 过期 token 走网关头路径也必须被拦截。
	ts := newUserInfoGateway(t, s)
	status, _ := requestUserInfoHTTP(t, ts.URL+"/api/auth/userinfo", "Bearer "+expiredToken)
	if status == http.StatusOK {
		t.Fatalf("expired token must not be accepted, got status %d", status)
	}
}
