package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// R108 auth-boundary probe. No DB required: it drives the real requireAuth wrapper
// and a mux shaped exactly like Handler() (root -> /api/ -> cors(requireAuth(mux))),
// so an exemption that reaches a protected handler is visible here.
func r108Handler(t *testing.T, key []byte) (http.Handler, *int) {
	t.Helper()
	s := &Server{jwtKey: key}
	reached := new(int)

	inner := http.NewServeMux()
	inner.HandleFunc("GET /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		*reached++
		w.WriteHeader(200)
		w.Write([]byte("PROTECTED"))
	})
	inner.HandleFunc("GET /api/auth/status", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte("exempt-by-design"))
	})
	inner.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte("exempt-by-design"))
	})

	api := cors(s.requireAuth(inner))
	root := http.NewServeMux()
	root.Handle("/api/", api)
	return root, reached
}

func TestR108AuthPathExemptionMatrix(t *testing.T) {
	key := []byte("r108-auth-boundary-key-0123456789")
	h, reached := r108Handler(t, key)

	cases := []struct {
		path   string
		exempt bool // whether the auth wrapper lets it through without a token
		note   string
	}{
		{"/api/tasks", false, "受保护端点，无 token"},
		{"/api/health", true, "有意免鉴权（R98）"},
		{"/api/auth/status", true, "有意免鉴权"},
		{"/api/auth/", true, "前缀本身"},
		{"/api/auth", false, "无尾斜杠不匹配前缀"},
		{"/api/auth/../tasks", true, "点段穿越：auth 前缀 + 受保护目标"},
		{"/api/auth/%2e%2e/tasks", true, "编码点段"},
		{"/api/auth/..%2ftasks", true, "编码斜杠"},
		{"/api/auth/./../tasks", true, "混合点段"},
		{"/api//auth//x", false, "双斜杠"},
		{"/API/TASKS", false, "大小写"},
		{"/api/Tasks", false, "路径大小写"},
		{"/api/tasks/", false, "尾斜杠"},
		{"/api/tasks;x=1", false, "矩阵参数"},
		{"/api/health/../tasks", true, "health 精确匹配后加点段"},
		{"/api/tasks#frag", false, "片段"},
		{"/api/auth/%2E%2E%2Ftasks", true, "大写编码"},
		{"/api/auth\\..\\tasks", false, "反斜杠（非分隔符）"},
	}

	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		body := rec.Body.String()
		gotProtected := strings.Contains(body, "PROTECTED")
		verdict := "OK"
		if gotProtected {
			verdict = "!! 免鉴权到达受保护 handler"
		}
		t.Logf("%-28s code=%-3d loc=%-22q reachedProtected=%-5v path=%q note=%s %s",
			c.path, rec.Code, rec.Header().Get("Location"), gotProtected,
			req.URL.Path, c.note, verdict)
		if gotProtected {
			t.Errorf("R108 鉴权绕过：%s 未经 token 到达了受保护 handler", c.path)
		}
	}
	t.Logf("受保护 handler 被无 token 到达次数 = %d", *reached)
}

// TestR108AuthTokenExtraction drives every token source and the negative cases.
func TestR108AuthTokenExtraction(t *testing.T) {
	key := []byte("r108-token-sources-key-0123456789")
	h, _ := r108Handler(t, key)

	good, err := signJWT(key)
	if err != nil {
		t.Fatal(err)
	}

	// 手工构造变体
	claims := jwt.RegisteredClaims{Subject: "ARTEX", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}
	expired := jwt.RegisteredClaims{Subject: "ARTEX", ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour))}
	noExp := jwt.RegisteredClaims{Subject: "ARTEX"}

	hs384, _ := jwt.NewWithClaims(jwt.SigningMethodHS384, claims).SignedString(key)
	hsNone, _ := jwt.NewWithClaims(jwt.SigningMethodNone, claims).SignedString(jwt.UnsafeAllowNoneSignatureType)
	algNoneFake := func() string {
		// alg=none，签名段留空
		tok, _ := jwt.NewWithClaims(jwt.SigningMethodNone, claims).SignedString(jwt.UnsafeAllowNoneSignatureType)
		parts := strings.Split(tok, ".")
		if len(parts) == 3 {
			return parts[0] + "." + parts[1] + "."
		}
		return tok
	}()
	wrongKey, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("another-key-entirely-0000000000"))
	expTok, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, expired).SignedString(key)
	noExpTok, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, noExp).SignedString(key)

	type row struct {
		name   string
		token  string
		header map[string]string
		// wantOK: true=必须接受, false=必须拒绝, "pin"=记录现状（不作断言）
		wantOK any
	}
	rows := []row{
		{"Bearer 有效", good, map[string]string{"Authorization": "Bearer " + good}, true},
		{"cookie 有效", good, nil, true},
		{"query 有效", good, nil, true},
		{"空 token", "", nil, false},
		{"垃圾 token", "not-a-jwt", map[string]string{"Authorization": "Bearer not-a-jwt"}, false},
		{"错密钥", wrongKey, map[string]string{"Authorization": "Bearer " + wrongKey}, false},
		{"已过期", expTok, map[string]string{"Authorization": "Bearer " + expTok}, false},
		{"无 exp 声明（只记录现状）", noExpTok, map[string]string{"Authorization": "Bearer " + noExpTok}, "pin"},
		{"HS384 同密钥", hs384, map[string]string{"Authorization": "Bearer " + hs384}, true},
		{"alg=none（UnsafeAllowNone 签发）", hsNone, map[string]string{"Authorization": "Bearer " + hsNone}, false},
		{"alg=none（签名段留空）", algNoneFake, map[string]string{"Authorization": "Bearer " + algNoneFake}, false},
		{"Bearer 前缀缺失", good, map[string]string{"Authorization": good}, false},
		{"Bearer 空值", "", map[string]string{"Authorization": "Bearer "}, false},
	}
	for _, r := range rows {
		req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
		if r.header != nil {
			for k, v := range r.header {
				req.Header.Set(k, v)
			}
		}
		switch r.name {
		case "cookie 有效":
			req.AddCookie(&http.Cookie{Name: "artex_token", Value: r.token})
		case "query 有效":
			req = httptest.NewRequest(http.MethodGet, "/api/tasks?token="+r.token, nil)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		ok := rec.Code == 200
		if r.wantOK == "pin" {
			// R108 观察项，只记录不改：verifyJWT 没有显式要求 exp 声明，因此一个
			// **用本机密钥正确签名**但缺少 exp 的 token 会被接受。它不构成鉴权绕过
			// （伪造者拿不到密钥），但意味着 token 不会自动失效。本轮保守：不收紧
			// （收紧会让所有无 exp 的历史 token 立即失效），只钉住现状。
			t.Logf("%-34s code=%-3d accepted=%-5v [记录现状，断言已跳过] %s", r.name, rec.Code, ok, "")
			continue
		}
		verdict := "OK"
		if ok != r.wantOK {
			verdict = "!! 与预期不符"
		}
		t.Logf("%-34s code=%-3d accepted=%-5v want=%-5v %s", r.name, rec.Code, ok, r.wantOK, verdict)
		if ok != r.wantOK {
			t.Errorf("R108 鉴权：%s 得到 accepted=%v，期望 %v", r.name, ok, r.wantOK)
		}
	}
}
