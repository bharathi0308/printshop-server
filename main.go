// PrintShop central server: permanent QR pages for many shops.
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Printer struct {
	Name  string `json:"name"`
	Label string `json:"label"`
}

type Shop struct {
	Slug     string         `json:"slug"`
	Name     string         `json:"name"`
	Key      string         `json:"key"`
	Created  int64          `json:"created"`
	LastSeen int64          `json:"-"`
	Total    int            `json:"total"`   // all requests ever received
	Printed  int            `json:"printed"` // requests the shop printed
	Days     map[string]int `json:"days"`    // requests per day (YYYY-MM-DD)
	Kind     string         `json:"kind"`    // "shop" or "school"
	Printers []Printer      `json:"printers"`
}

// A school has many students behind one Wi-Fi (one public IP), so its limits are higher.
func (sh *Shop) ipLimit() int {
	if sh.Kind == "school" {
		return 600
	}
	return 15
}

func (sh *Shop) pendingLimit() int {
	if sh.Kind == "school" {
		return 300
	}
	return 100
}

type Job struct {
	ID       string `json:"id"`
	Shop     string `json:"shop"`
	Filename string `json:"filename"`
	Ext      string `json:"ext"`
	Customer string `json:"customer"`
	Color    string `json:"color"`
	Sides    string `json:"sides"`
	Printer  string `json:"printer"`
	Copies   int    `json:"copies"`
	Status   string `json:"status"` // pending printing printed failed rejected
	Created  int64  `json:"created"`
}

type State struct {
	AdminKey string           `json:"admin_key"`
	Shops    map[string]*Shop `json:"shops"`
	Jobs     []*Job           `json:"jobs"`
}

var tz = time.FixedZone("local", 330*60) // default India time (UTC+5:30); override with PRINTSHOP_TZ_MIN

func today() string { return time.Now().In(tz).Format("2006-01-02") }

var (
	mu      sync.Mutex
	st      = &State{Shops: map[string]*Shop{}}
	dataDir string
	fileDir string
	rateMu  sync.Mutex
	rates   = map[string][]time.Time{}
)

func randStr(n int, alphabet string) string {
	b := make([]byte, n)
	rand.Read(b)
	out := make([]byte, n)
	for i := range b {
		out[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(out)
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// save must be called with mu held.
func save() {
	b, _ := json.Marshal(st)
	tmp := filepath.Join(dataDir, "state.json.tmp")
	if os.WriteFile(tmp, b, 0600) == nil {
		os.Rename(tmp, filepath.Join(dataDir, "state.json"))
	}
}

func load() {
	b, err := os.ReadFile(filepath.Join(dataDir, "state.json"))
	if err == nil {
		json.Unmarshal(b, st)
	}
	if st.Shops == nil {
		st.Shops = map[string]*Shop{}
	}
}

var trustProxy = os.Getenv("PRINTSHOP_TRUST_PROXY") == "1"

func clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if trustProxy || host == "127.0.0.1" || host == "::1" {
		if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
			return strings.TrimSpace(strings.Split(xf, ",")[0])
		}
	}
	return host
}

func rateOK(key string, max int, per time.Duration) bool {
	rateMu.Lock()
	defer rateMu.Unlock()
	cut := time.Now().Add(-per)
	var keep []time.Time
	for _, t := range rates[key] {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	if len(keep) >= max {
		rates[key] = keep
		return false
	}
	rates[key] = append(keep, time.Now())
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 30 {
		s = strings.Trim(s[:30], "-")
	}
	if s == "" {
		s = "shop"
	}
	return s
}

// ----------------------------------------------------------- shop API
func register(w http.ResponseWriter, r *http.Request) {
	if !rateOK("reg:"+clientIP(r), 10, time.Hour) {
		writeJSON(w, 429, map[string]string{"error": "Too many registrations, try later"})
		return
	}
	var in struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 60 {
		writeJSON(w, 400, map[string]string{"error": "Invalid shop name"})
		return
	}
	mu.Lock()
	defer mu.Unlock()
	var slug string
	for {
		slug = slugify(name) + "-" + randStr(4, "abcdefghjkmnpqrstuvwxyz23456789")
		if _, ok := st.Shops[slug]; !ok {
			break
		}
	}
	sh := &Shop{Slug: slug, Name: name, Key: randHex(16), Created: time.Now().Unix(), Kind: cleanKind(in.Kind)}
	st.Shops[slug] = sh
	save()
	writeJSON(w, 200, map[string]string{"slug": sh.Slug, "key": sh.Key})
}

func cleanKind(k string) string {
	if k == "school" {
		return "school"
	}
	return "shop"
}

var slugRe = regexp.MustCompile(`^[a-z0-9-]{3,45}$`)
var keyRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// restore lets a shop re-create its own identity (same slug + key) if the server lost its data.
func restore(w http.ResponseWriter, r *http.Request) {
	if !rateOK("res:"+clientIP(r), 30, time.Hour) {
		writeJSON(w, 429, map[string]string{"error": "Too many requests"})
		return
	}
	var in struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
		Key  string `json:"key"`
		Kind string `json:"kind"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 60 || !slugRe.MatchString(in.Slug) || !keyRe.MatchString(in.Key) {
		writeJSON(w, 400, map[string]string{"error": "Invalid data"})
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if sh, ok := st.Shops[in.Slug]; ok {
		if subtle.ConstantTimeCompare([]byte(sh.Key), []byte(in.Key)) == 1 {
			writeJSON(w, 200, map[string]bool{"ok": true})
		} else {
			writeJSON(w, 409, map[string]string{"error": "Shop already exists with a different key"})
		}
		return
	}
	st.Shops[in.Slug] = &Shop{Slug: in.Slug, Name: in.Name, Key: in.Key, Created: time.Now().Unix(), Kind: cleanKind(in.Kind)}
	save()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func authShop(w http.ResponseWriter, r *http.Request) *Shop {
	mu.Lock()
	sh := st.Shops[r.PathValue("slug")]
	mu.Unlock()
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if sh == nil || subtle.ConstantTimeCompare([]byte(tok), []byte(sh.Key)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return nil
	}
	return sh
}

func shopJobs(w http.ResponseWriter, r *http.Request) {
	sh := authShop(w, r)
	if sh == nil {
		return
	}
	mu.Lock()
	sh.LastSeen = time.Now().Unix()
	out := []*Job{}
	for _, j := range st.Jobs {
		if j.Shop == sh.Slug && j.Status == "pending" {
			out = append(out, j)
		}
	}
	mu.Unlock()
	writeJSON(w, 200, out)
}

func findJob(slug, id string) *Job {
	for _, j := range st.Jobs {
		if j.ID == id && j.Shop == slug {
			return j
		}
	}
	return nil
}

func shopPrinters(w http.ResponseWriter, r *http.Request) {
	sh := authShop(w, r)
	if sh == nil {
		return
	}
	var in []Printer
	json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in)
	clean := []Printer{}
	for _, p := range in {
		p.Name = strings.TrimSpace(p.Name)
		p.Label = strings.TrimSpace(p.Label)
		if p.Name == "" || len(p.Name) > 120 {
			continue
		}
		if p.Label == "" {
			p.Label = p.Name
		}
		if len(p.Label) > 60 {
			p.Label = p.Label[:60]
		}
		clean = append(clean, p)
		if len(clean) >= 20 {
			break
		}
	}
	mu.Lock()
	sh.Printers = clean
	save()
	mu.Unlock()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func shopFile(w http.ResponseWriter, r *http.Request) {
	sh := authShop(w, r)
	if sh == nil {
		return
	}
	mu.Lock()
	j := findJob(sh.Slug, r.PathValue("id"))
	var path string
	if j != nil {
		path = filepath.Join(fileDir, j.ID+j.Ext)
	}
	mu.Unlock()
	if j == nil {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, path)
}

func shopStatus(w http.ResponseWriter, r *http.Request) {
	sh := authShop(w, r)
	if sh == nil {
		return
	}
	var in struct {
		Status string `json:"status"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&in)
	switch in.Status {
	case "printing", "printed", "failed", "rejected":
	default:
		writeJSON(w, 400, map[string]string{"error": "bad status"})
		return
	}
	mu.Lock()
	defer mu.Unlock()
	j := findJob(sh.Slug, r.PathValue("id"))
	if j == nil {
		http.NotFound(w, r)
		return
	}
	if in.Status == "printed" && j.Status != "printed" {
		sh.Printed++
	}
	j.Status = in.Status
	if in.Status != "printing" {
		os.Remove(filepath.Join(fileDir, j.ID+j.Ext)) // customer files are not kept
	}
	save()
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// ------------------------------------------------------------ customer
var customerTpl = template.Must(template.New("c").Parse(`<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Shop}} - Print</title>
<style>
*{box-sizing:border-box}body{font-family:system-ui,Segoe UI,Arial;margin:0;background:#f3f4f6;color:#111}
.wrap{max-width:460px;margin:0 auto;padding:20px}h1{font-size:22px;margin:8px 0 2px}.sub{color:#555;margin:0 0 18px}
.card{background:#fff;border-radius:14px;padding:18px;box-shadow:0 1px 4px #0002;margin-bottom:14px}
label.t{display:block;font-weight:600;margin-bottom:8px}
input[type=file],input[type=text]{width:100%;padding:12px;border:1px solid #ccc;border-radius:10px;background:#fafafa;font-size:16px}
.opt{display:flex;gap:10px}.opt label{flex:1;border:2px solid #ddd;border-radius:10px;padding:12px;text-align:center;cursor:pointer}
.opt input{display:none}.opt label:has(input:checked){border-color:#2563eb;background:#eff6ff;font-weight:700}
button{width:100%;padding:14px;border:0;border-radius:12px;background:#2563eb;color:#fff;font-size:17px;font-weight:600}
button:disabled{opacity:.6}.msg{text-align:center;padding:14px;border-radius:10px;margin-top:10px}
.ok{background:#dcfce7;color:#166534}.err{background:#fee2e2;color:#991b1b}.warn{background:#fef3c7;color:#92400e;padding:10px 14px;border-radius:10px;margin-bottom:14px}
</style></head><body><div class="wrap"><h1>{{.Shop}}</h1><p class="sub">Send a file to print</p>
{{if .Offline}}<div class="warn">The shop's computer looks offline right now. You can still send your file; it will print when the shop is back online.</div>{{end}}
<form id="f">
<div class="card"><label class="t">Choose file (PDF, JPG, PNG)</label>
<input type="file" name="file" accept=".pdf,.jpg,.jpeg,.png,image/*,application/pdf" required></div>
{{if gt (len .Printers) 1}}<div class="card"><label class="t">Printer</label>
<select name="printer" required style="width:100%;padding:12px;border:1px solid #ccc;border-radius:10px;background:#fafafa;font-size:16px">
<option value="" disabled selected>Choose a printer...</option>{{range .Printers}}<option value="{{.Name}}">{{.Label}}</option>{{end}}</select></div>{{end}}
<div class="card"><label class="t">Colour</label><div class="opt">
<label><input type="radio" name="color" value="bw" checked>Black &amp; White</label>
<label><input type="radio" name="color" value="color">Colour</label></div></div>
<div class="card"><label class="t">Sides</label><div class="opt">
<label><input type="radio" name="sides" value="single" checked>Front only</label>
<label><input type="radio" name="sides" value="double">Front &amp; Back</label></div></div>
<div class="card"><label class="t">Copies</label>
<input type="number" name="copies" value="1" min="1" max="50" inputmode="numeric" style="width:100%;padding:12px;border:1px solid #ccc;border-radius:10px;background:#fafafa;font-size:16px"></div>
<div class="card"><label class="t">Your name / class (optional)</label>
<input type="text" name="name" maxlength="40" placeholder="So they can find your print"></div>
<button id="b" type="submit">Submit</button><div id="m"></div></form></div>
<script>
const base=location.pathname.replace(/\/+$/,'');
const labels={pending:'Waiting for the shop to approve...',printing:'Printing now...',printed:'Printed! Please collect it from the shop.',rejected:'The shop could not print this file.',failed:'There was a printing problem. Please ask the shop.'};
async function track(id,token){
 const m=document.getElementById('m');
 for(let i=0;i<600;i++){await new Promise(s=>setTimeout(s,3000));
  try{const s=await (await fetch(base+'/job/'+id)).json();
   m.className='msg '+(s.status=='rejected'||s.status=='failed'?'err':'ok');
   m.textContent='Token '+token+': '+(labels[s.status]||s.status);
   if(['printed','rejected','failed'].includes(s.status))return;}catch(e){}}
}
document.getElementById('f').onsubmit=async e=>{e.preventDefault();
const b=document.getElementById('b'),m=document.getElementById('m');b.disabled=true;b.textContent='Sending...';m.className='';m.textContent='';
try{const r=await fetch(base+'/submit',{method:'POST',body:new FormData(e.target)});const j=await r.json();
if(r.ok){m.className='msg ok';m.textContent='Sent! Token '+j.token+': '+labels.pending;e.target.reset();track(j.id,j.token);}
else{m.className='msg err';m.textContent=j.error||'Failed';}}catch(x){m.className='msg err';m.textContent='Network error';}
b.disabled=false;b.textContent='Submit';};
</script></body></html>`))

func customerPage(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	sh := st.Shops[r.PathValue("slug")]
	var name string
	var printers []Printer
	offline := true
	if sh != nil {
		name = sh.Name
		printers = append(printers, sh.Printers...)
		offline = time.Now().Unix()-sh.LastSeen > 120
	}
	mu.Unlock()
	if sh == nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><body style="font-family:system-ui,Arial;text-align:center;padding:40px"><h2>Not available right now</h2><p>This print service is not ready yet. Please wait a minute and scan again, or ask the office.</p></body>`)
		return
	}
	customerTpl.Execute(w, map[string]any{"Shop": name, "Offline": offline, "Printers": printers})
}

func magicExt(b []byte) string {
	switch {
	case len(b) >= 4 && string(b[:4]) == "%PDF":
		return ".pdf"
	case len(b) >= 4 && b[0] == 0x89 && string(b[1:4]) == "PNG":
		return ".png"
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return ".jpg"
	}
	return ""
}

func customerSubmit(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	mu.Lock()
	sh := st.Shops[slug]
	pending := 0
	for _, j := range st.Jobs {
		if j.Shop == slug && j.Status == "pending" {
			pending++
		}
	}
	var printers []Printer
	ipLimit, pendLimit := 15, 100
	if sh != nil {
		printers = append(printers, sh.Printers...)
		ipLimit, pendLimit = sh.ipLimit(), sh.pendingLimit()
	}
	mu.Unlock()
	if sh == nil {
		writeJSON(w, 404, map[string]string{"error": "Shop not found"})
		return
	}
	if !rateOK("sub:"+slug+":"+clientIP(r), ipLimit, time.Hour) {
		writeJSON(w, 429, map[string]string{"error": "Too many requests. Please try again later."})
		return
	}
	if pending >= pendLimit {
		writeJSON(w, 503, map[string]string{"error": "The shop queue is full. Please try later."})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 51<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSON(w, 400, map[string]string{"error": "File too large (max 50 MB)"})
		return
	}
	chosen := ""
	switch {
	case len(printers) == 1:
		chosen = printers[0].Name
	case len(printers) > 1:
		want := r.FormValue("printer")
		for _, p := range printers {
			if p.Name == want {
				chosen = p.Name
			}
		}
		if chosen == "" {
			writeJSON(w, 400, map[string]string{"error": "Please choose a printer"})
			return
		}
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "Please choose a file"})
		return
	}
	defer file.Close()
	head := make([]byte, 8)
	n, _ := io.ReadFull(file, head)
	ext := magicExt(head[:n])
	if ext == "" {
		writeJSON(w, 400, map[string]string{"error": "Only PDF, JPG and PNG files are allowed"})
		return
	}
	file.Seek(0, io.SeekStart)
	id := randHex(16)
	out, err := os.Create(filepath.Join(fileDir, id+ext))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "Server error"})
		return
	}
	io.Copy(out, file)
	out.Close()
	color, sides := "bw", "single"
	if r.FormValue("color") == "color" {
		color = "color"
	}
	if r.FormValue("sides") == "double" {
		sides = "double"
	}
	copies, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("copies")))
	if copies < 1 {
		copies = 1
	}
	if copies > 50 {
		copies = 50
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if len(name) > 40 {
		name = name[:40]
	}
	fn := filepath.Base(hdr.Filename)
	if len(fn) > 80 {
		fn = fn[:80]
	}
	j := &Job{ID: id, Shop: slug, Filename: fn, Ext: ext, Customer: name, Color: color, Sides: sides, Printer: chosen, Copies: copies,
		Status: "pending", Created: time.Now().UnixMilli()}
	mu.Lock()
	st.Jobs = append(st.Jobs, j)
	sh.Total++
	if sh.Days == nil {
		sh.Days = map[string]int{}
	}
	sh.Days[today()]++
	save()
	mu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true, "id": id, "token": strings.ToUpper(id[:4])})
}

func customerJob(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	j := findJob(r.PathValue("slug"), r.PathValue("id"))
	status := ""
	if j != nil {
		status = j.Status
	}
	mu.Unlock()
	if j == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, 200, map[string]string{"status": status})
}

// --------------------------------------------------------------- admin
var adminTpl = template.Must(template.New("a").Parse(`<!doctype html><html><head><meta charset="utf-8"><title>PrintShop Admin</title>
<style>body{font-family:system-ui,Arial;margin:24px;background:#f3f4f6}table{border-collapse:collapse;background:#fff}
td,th{padding:8px 14px;border-bottom:1px solid #e5e7eb;text-align:left}.on{color:#16a34a;font-weight:600}.off{color:#9ca3af}
.sum{display:flex;gap:14px;margin:14px 0 20px;flex-wrap:wrap}.box{background:#fff;border-radius:12px;padding:14px 20px;box-shadow:0 1px 4px #0002}
.box b{display:block;font-size:26px}</style></head><body>
<h2>PrintShop - {{len .Shops}} shops</h2>
<div class="sum">
<div class="box"><b>{{.Online}}</b>shops online now</div>
<div class="box"><b>{{.Today}}</b>requests today</div>
<div class="box"><b>{{.Month}}</b>requests this month</div>
<div class="box"><b>{{.Total}}</b>requests in total</div>
<div class="box"><b>{{.Printed}}</b>printed in total</div></div>
<table><tr><th>Shop</th><th>QR link</th><th>Status</th><th>Today</th><th>This month</th><th>Total</th><th>Printed</th><th>Waiting</th><th>Registered</th></tr>
{{range .Rows}}<tr><td>{{.Name}}</td><td><a href="/s/{{.Slug}}">/s/{{.Slug}}</a></td>
<td class="{{if .Online}}on{{else}}off{{end}}">{{if .Online}}online{{else}}offline{{end}}</td>
<td>{{.Today}}</td><td>{{.Month}}</td><td>{{.Total}}</td><td>{{.Printed}}</td><td>{{.Pending}}</td><td>{{.Created}}</td></tr>{{end}}
</table>
<p style="color:#666">One "request" = one file a customer sent. Counts are not unique people.</p></body></html>`))

func admin(w http.ResponseWriter, r *http.Request) {
	_, p, ok := r.BasicAuth()
	mu.Lock()
	key := st.AdminKey
	mu.Unlock()
	if !ok || subtle.ConstantTimeCompare([]byte(p), []byte(key)) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="PrintShop admin"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	type row struct {
		Name, Slug, Created                   string
		Online                                bool
		Pending, Total, Printed, Today, Month int
	}
	day := today()
	month := day[:7]
	var sum struct{ Online, Today, Month, Total, Printed int }
	mu.Lock()
	rows := []row{}
	for _, s := range st.Shops {
		x := row{Name: s.Name, Slug: s.Slug, Created: time.Unix(s.Created, 0).In(tz).Format("02 Jan 2006"),
			Online: time.Now().Unix()-s.LastSeen < 120, Total: s.Total, Printed: s.Printed, Today: s.Days[day]}
		for d, n := range s.Days {
			if strings.HasPrefix(d, month) {
				x.Month += n
			}
		}
		for _, j := range st.Jobs {
			if j.Shop == s.Slug && j.Status == "pending" {
				x.Pending++
			}
		}
		if x.Online {
			sum.Online++
		}
		sum.Today += x.Today
		sum.Month += x.Month
		sum.Total += x.Total
		sum.Printed += x.Printed
		rows = append(rows, x)
	}
	mu.Unlock()
	sort.Slice(rows, func(i, k int) bool { return rows[i].Total > rows[k].Total })
	adminTpl.Execute(w, map[string]any{"Shops": rows, "Rows": rows, "Online": sum.Online, "Today": sum.Today,
		"Month": sum.Month, "Total": sum.Total, "Printed": sum.Printed})
}

func cleanup() {
	for {
		time.Sleep(time.Hour)
		cut := time.Now().Add(-24 * time.Hour).UnixMilli()
		mu.Lock()
		keep := st.Jobs[:0]
		for _, j := range st.Jobs {
			if j.Created < cut {
				os.Remove(filepath.Join(fileDir, j.ID+j.Ext))
			} else {
				keep = append(keep, j)
			}
		}
		st.Jobs = keep
		save()
		mu.Unlock()
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	flag.StringVar(&dataDir, "data", "./data", "data directory")
	flag.Parse()
	if p := os.Getenv("PORT"); p != "" {
		*addr = ":" + p
	}
	if v := os.Getenv("PRINTSHOP_TZ_MIN"); v != "" {
		var m int
		if _, err := fmt.Sscanf(v, "%d", &m); err == nil {
			tz = time.FixedZone("local", m*60)
		}
	}
	fileDir = filepath.Join(dataDir, "files")
	os.MkdirAll(fileDir, 0700)
	load()
	if k := os.Getenv("PRINTSHOP_ADMIN_KEY"); k != "" {
		st.AdminKey = k
	} else if st.AdminKey == "" {
		st.AdminKey = randHex(8)
		log.Println("Generated admin password:", st.AdminKey)
	}
	mu.Lock()
	save()
	mu.Unlock()
	go cleanup()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "PrintShop server is running.") })
	mux.HandleFunc("POST /api/register", register)
	mux.HandleFunc("POST /api/restore", restore)
	mux.HandleFunc("GET /api/shops/{slug}/jobs", shopJobs)
	mux.HandleFunc("PUT /api/shops/{slug}/printers", shopPrinters)
	mux.HandleFunc("GET /api/shops/{slug}/jobs/{id}/file", shopFile)
	mux.HandleFunc("POST /api/shops/{slug}/jobs/{id}/status", shopStatus)
	mux.HandleFunc("GET /s/{slug}", customerPage)
	mux.HandleFunc("POST /s/{slug}/submit", customerSubmit)
	mux.HandleFunc("GET /s/{slug}/job/{id}", customerJob)
	mux.HandleFunc("GET /admin", admin)
	log.Println("PrintShop server listening on", *addr)
	log.Fatal((&http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 15 * time.Second}).ListenAndServe())
}
