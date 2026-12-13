package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"html/template"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	sessionCookie = "smtp_session"
	sessionTTL    = 7 * 24 * time.Hour
	httpPrefix    = "/smtp-server" // HTTP服务的统一地址前缀
)

// EMLFile 目录中的一个 .eml 文件
type EMLFile struct {
	Name      string
	Size      int64
	CreatedAt time.Time
}

// emlView 列表页中单个邮件的展示数据
type emlView struct {
	Index       int
	Name        string
	Size        string
	CreatedAt   string
	DownloadURL template.URL
}

// indexData 列表页数据
type indexData struct {
	Files  []emlView
	Count  int
	Dir    string
	Prefix string
}

// loginData 登录页数据
type loginData struct {
	Error  string
	Prefix string
}

// httpServer HTTP服务
type httpServer struct {
	dir      string // 邮件所在目录
	password string // 查看密码，为空表示不需要密码
	authKey  []byte // 签名会话 Cookie 的随机密钥
}

var (
	indexTemplate = template.Must(template.New("index").Parse(indexHTML))
	loginTemplate = template.Must(template.New("login").Parse(loginHTML))
)

// startHTTPServer 启动HTTP服务，提供当前目录 .eml 文件的列表和下载
// bind 为空表示监听所有网卡，password 非空时查看邮件列表需要先输入密码
func startHTTPServer(port int, bind string, dir string, password string) error {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("生成会话密钥失败: %v", err)
	}

	s := &httpServer{dir: dir, password: password, authKey: key}

	mux := http.NewServeMux()
	mux.HandleFunc(httpPrefix+"/", s.handleIndex)
	mux.HandleFunc(httpPrefix+"/login", s.handleLogin)
	mux.HandleFunc(httpPrefix+"/logout", s.handleLogout)
	mux.HandleFunc(httpPrefix+"/download", s.handleDownload)
	// 根路径跳转到带前缀的地址
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpPrefix+"/", http.StatusSeeOther)
	})

	addr := net.JoinHostPort(bind, strconv.Itoa(port))
	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	display := addr
	if bind == "" {
		display = "0.0.0.0:" + strconv.Itoa(port)
	}
	fmt.Printf("HTTP服务已启动: http://%s%s/ (邮件目录: %s)\n", display, httpPrefix, dir)
	if bind == "" {
		fmt.Println("  监听所有网卡，外部可直接访问")
	}
	if password == "" {
		fmt.Println("  注意: 未设置查看密码，任何人都可以访问邮件列表")
	} else {
		fmt.Println("  查看邮件列表需要密码")
	}

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// handleIndex 邮件列表页
func (s *httpServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != httpPrefix+"/" {
		http.NotFound(w, r)
		return
	}

	// 需要密码时，未登录先跳转到登录页
	if !s.authorized(r) {
		http.Redirect(w, r, httpPrefix+"/login", http.StatusSeeOther)
		return
	}

	dir, err := os.Getwd()
	if err != nil {
		dir = s.dir
	}

	files, err := listEMLFiles(dir)
	if err != nil {
		http.Error(w, fmt.Sprintf("读取目录失败: %v", err), http.StatusInternalServerError)
		return
	}

	data := indexData{
		Files:  make([]emlView, 0, len(files)),
		Count:  len(files),
		Dir:    dir,
		Prefix: httpPrefix,
	}
	for i, f := range files {
		data.Files = append(data.Files, emlView{
			Index:       i + 1,
			Name:        f.Name,
			Size:        humanSize(f.Size),
			CreatedAt:   f.CreatedAt.Format("2006-01-02 15:04:05"),
			DownloadURL: template.URL(httpPrefix + "/download?name=" + url.QueryEscape(f.Name)),
		})
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := indexTemplate.Execute(w, data); err != nil {
		fmt.Printf("渲染邮件列表失败: %v\n", err)
	}
}

// handleLogin 登录页，校验密码后写入会话 Cookie
func (s *httpServer) handleLogin(w http.ResponseWriter, r *http.Request) {
	// 没有设置密码时直接进入邮件列表
	if s.password == "" {
		http.Redirect(w, r, httpPrefix+"/", http.StatusSeeOther)
		return
	}

	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "表单解析失败", http.StatusBadRequest)
			return
		}

		password := r.FormValue("password")
		if subtle.ConstantTimeCompare([]byte(password), []byte(s.password)) == 1 {
			http.SetCookie(w, &http.Cookie{
				Name:     sessionCookie,
				Value:    s.newSession(),
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
				MaxAge:   int(sessionTTL.Seconds()),
			})
			http.Redirect(w, r, httpPrefix+"/", http.StatusSeeOther)
			return
		}

		w.WriteHeader(http.StatusUnauthorized)
		s.renderLogin(w, "密码错误")
		return
	}

	s.renderLogin(w, "")
}

// handleLogout 退出登录，清除会话 Cookie
func (s *httpServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	http.Redirect(w, r, httpPrefix+"/login", http.StatusSeeOther)
}

// handleDownload 下载指定的 .eml 文件
func (s *httpServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	// 需要密码时，未登录不允许下载
	if !s.authorized(r) {
		http.Error(w, "需要登录后才能下载", http.StatusUnauthorized)
		return
	}

	name := r.URL.Query().Get("name")
	// 只取文件名，防止通过 ../ 跳出邮件目录
	name = filepath.Base(filepath.FromSlash(name))
	if name == "" || name == "." || name == string(filepath.Separator) {
		http.Error(w, "非法的文件名", http.StatusBadRequest)
		return
	}
	if !strings.EqualFold(filepath.Ext(name), ".eml") {
		http.Error(w, "只允许下载 .eml 文件", http.StatusBadRequest)
		return
	}

	dir, err := os.Getwd()
	if err != nil {
		dir = s.dir
	}

	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		http.Error(w, fmt.Sprintf("文件不存在: %s", name), http.StatusNotFound)
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		http.Error(w, fmt.Sprintf("读取文件失败: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, info.ModTime(), file)
}

// renderLogin 渲染登录页
func (s *httpServer) renderLogin(w http.ResponseWriter, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := loginTemplate.Execute(w, loginData{Error: errMsg, Prefix: httpPrefix}); err != nil {
		fmt.Printf("渲染登录页失败: %v\n", err)
	}
}

// newSession 生成带签名的会话令牌
func (s *httpServer) newSession() string {
	expire := strconv.FormatInt(time.Now().Add(sessionTTL).Unix(), 10)
	mac := hmac.New(sha256.New, s.authKey)
	mac.Write([]byte(expire))
	return expire + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// validSession 校验会话令牌是否有效
func (s *httpServer) validSession(token string) bool {
	expire, sig, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}

	mac := hmac.New(sha256.New, s.authKey)
	mac.Write([]byte(expire))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return false
	}

	exp, err := strconv.ParseInt(expire, 10, 64)
	if err != nil {
		return false
	}
	return time.Now().Unix() < exp
}

// authorized 判断请求是否已通过密码验证
func (s *httpServer) authorized(r *http.Request) bool {
	if s.password == "" {
		return true
	}

	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	return s.validSession(cookie.Value)
}

// listEMLFiles 列出目录下所有 .eml 文件，按创建时间倒序排列
func listEMLFiles(dir string) ([]EMLFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	files := make([]EMLFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".eml") {
			continue
		}

		path := filepath.Join(dir, entry.Name())
		info, err := os.Stat(path)
		if err != nil {
			// 文件可能已被删除或无权限读取，跳过
			continue
		}

		files = append(files, EMLFile{
			Name:      entry.Name(),
			Size:      info.Size(),
			CreatedAt: creationTime(path, info),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		if !files[i].CreatedAt.Equal(files[j].CreatedAt) {
			return files[i].CreatedAt.After(files[j].CreatedAt)
		}
		return files[i].Name < files[j].Name
	})

	return files, nil
}

// humanSize 把字节数格式化成易读的形式
func humanSize(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit && exp < 3; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(size)/float64(div), "KMGT"[exp])
}

// indexHTML 邮件列表页
const indexHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>邮件列表 ({{.Count}})</title>
<style>
body { font-family: -apple-system, "Segoe UI", "Helvetica Neue", Arial, "PingFang SC", "Microsoft YaHei", sans-serif; margin: 24px; color: #222; }
h1 { font-size: 20px; margin-bottom: 12px; }
.count { color: #888; font-weight: normal; font-size: 14px; }
.logout { float: right; font-size: 14px; }
#filter { padding: 6px 10px; width: 340px; margin-bottom: 12px; border: 1px solid #ccc; border-radius: 4px; }
table { border-collapse: collapse; width: 100%; }
th, td { border-bottom: 1px solid #eee; padding: 6px 10px; text-align: left; font-size: 14px; }
th { background: #fafafa; position: sticky; top: 0; }
td.num, td.size, td.time { white-space: nowrap; color: #666; }
td.num { width: 60px; }
td.size, td.time { width: 160px; }
a { color: #0b64c8; text-decoration: none; }
a:hover { text-decoration: underline; }
</style>
</head>
<body>
<a class="logout" href="{{.Prefix}}/logout">退出</a>
<h1>邮件列表 <span class="count">{{.Count}} 封 &middot; {{.Dir}}</span></h1>
<input id="filter" type="search" placeholder="按文件名过滤...">
<table>
<thead><tr><th>#</th><th>文件名</th><th>大小</th><th>创建时间</th></tr></thead>
<tbody>
{{range .Files}}<tr><td class="num">{{.Index}}</td><td><a href="{{.DownloadURL}}" download>{{.Name}}</a></td><td class="size">{{.Size}}</td><td class="time">{{.CreatedAt}}</td></tr>
{{end}}
</tbody>
</table>
<script>
function filterRows() {
  var key = document.getElementById('filter').value.toLowerCase();
  var rows = document.querySelectorAll('tbody tr');
  for (var i = 0; i < rows.length; i++) {
    var name = rows[i].getElementsByTagName('td')[1].textContent.toLowerCase();
    rows[i].style.display = (key && name.indexOf(key) < 0) ? 'none' : '';
  }
}
document.getElementById('filter').addEventListener('input', filterRows);
</script>
</body>
</html>
`

// loginHTML 登录页
const loginHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>请输入密码</title>
<style>
body { font-family: -apple-system, "Segoe UI", "Helvetica Neue", Arial, "PingFang SC", "Microsoft YaHei", sans-serif; margin: 0; display: flex; align-items: center; justify-content: center; height: 90vh; }
form { text-align: center; }
input { padding: 8px 10px; width: 240px; font-size: 15px; }
button { padding: 8px 20px; font-size: 15px; cursor: pointer; }
.error { color: #c00; margin-top: 10px; }
</style>
</head>
<body>
<form method="post" action="{{.Prefix}}/login">
<h2>邮件列表</h2>
<input type="password" name="password" placeholder="请输入密码" autofocus>
<div><button type="submit">登录</button></div>
{{if .Error}}<div class="error">{{.Error}}</div>{{end}}
</form>
</body>
</html>
`
