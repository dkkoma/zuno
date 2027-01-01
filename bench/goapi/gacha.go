package goapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"math"
	randv2 "math/rand/v2"
	"os"
	"strconv"
	"strings"
	"time"
)

// examples/gacha.zn の /gacha/draw と /home を、手書きで最適化したもの。
// zuno のコンパイラが自動で行うこと (読み取りと INSERT をまとめる) も、全て手で書いてある。メモリの割り当ては 1 リクエストあたり 0 回。
// 計測のためのものなので、再送への返事と、デッドロックのやり直しは省いている (Go に有利)。

type Item struct {
	ID   int32  `json:"id"`
	Name string `json:"name"`
	Rare bool   `json:"rare"`
}

type Banner struct {
	ID     int32     `json:"id"`
	Cost   int32     `json:"cost"`
	Starts time.Time `json:"starts"`
	Ends   time.Time `json:"ends"`
	Prizes []struct {
		ItemID int32 `json:"item_id"`
		Weight int32 `json:"weight"`
	} `json:"prizes"`
}

type Master struct {
	Items   map[int32]*Item
	Banners map[int32]*Banner
	Version string
	key     []byte
	keyID   byte
}

func LoadMaster() *Master {
	data, err := os.ReadFile(os.Getenv("MASTER_FILE"))
	if err != nil {
		panic(err)
	}
	var file struct {
		Item   []*Item
		Banner []*Banner
	}
	if err := json.Unmarshal(data, &file); err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	m := &Master{Items: map[int32]*Item{}, Banners: map[int32]*Banner{}, Version: hex.EncodeToString(sum[:8])}
	for _, v := range file.Item {
		m.Items[v.ID] = v
	}
	for _, v := range file.Banner {
		m.Banners[v.ID] = v
	}
	number, key, _ := strings.Cut(os.Getenv("TOKEN_KEYS"), ":")
	n, err := strconv.Atoi(number)
	if err != nil {
		panic(err)
	}
	m.keyID = byte(n)
	if m.key, err = hex.DecodeString(key); err != nil {
		panic(err)
	}
	return m
}

// Token は、計測のためのトークンを作る。
func Token(key []byte, number byte, player int64) string {
	b := binary.LittleEndian.AppendUint64(nil, uint64(time.Now().Unix()+3600)<<8|uint64(number))
	b = binary.LittleEndian.AppendUint64(b, uint64(player))
	mac := hmac.New(sha256.New, key)
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(b))
}

// Draw は、リクエスト 1 つの処理に使う作業場所。MySQL の接続 1 本につき 1 つ。
type Draw struct {
	m   *Master
	mac hash.Hash
	sha hash.Hash
	rng *randv2.ChaCha8
	id  [16]byte

	SQL []byte // 次に送るもの
	RX  []byte // 届いたもの
	Out []byte // レスポンス
	Log []byte

	path    byte // 'd' か 'h'
	step    int
	player  int64
	bearer  [71]byte
	hasAuth bool
	key     [64]byte
	keyLen  int
	body    []byte
	request [32]byte
	banner  *Banner
	count   int
	gems    int64
	items   [10]*Item
	now     time.Time
}

func NewDraw(m *Master) *Draw {
	d := &Draw{m: m, mac: hmac.New(sha256.New, m.key), sha: sha256.New()}
	var seed [32]byte
	rand.Read(seed[:])
	d.rng = randv2.NewChaCha8(seed)
	rand.Read(d.id[:])
	d.SQL = make([]byte, 0, 1<<14)
	d.RX = make([]byte, 0, 1<<15)
	d.Out = make([]byte, 0, 1<<14)
	d.Log = make([]byte, 0, 1<<14)
	d.body = make([]byte, 0, 1<<12)
	return d
}

var errRequest = errors.New("bad request")

// Parse は、届いたリクエストを写し取る。使った長さを返す。0 なら続きが必要。
func (d *Draw) Parse(in []byte) (int, error) {
	if len(in) < 5 {
		return 0, nil
	}
	if string(in[:5]) != "POST " {
		return 0, errRequest
	}
	i := bytes.IndexByte(in, '\n')
	if i < 0 {
		return 0, nil
	}
	switch line := in[5:i]; string(line) {
	case "/gacha/draw HTTP/1.1\r":
		d.path = 'd'
	case "/home HTTP/1.1\r":
		d.path = 'h'
	default:
		return 0, errRequest
	}
	i++
	length := -1
	d.hasAuth, d.keyLen = false, 0
	for {
		nl := bytes.IndexByte(in[i:], '\n')
		if nl < 0 {
			return 0, nil
		}
		line := in[i : i+nl]
		i += nl + 1
		if len(line) == 1 {
			break
		}
		if len(line) < 15 {
			continue
		}
		switch {
		case line[14] == ':' && lowerEqual(line[:14], clName):
			length = 0
			for _, c := range bytes.TrimSpace(line[15:]) {
				if c < '0' || c > '9' || length > 1<<20 {
					return 0, errRequest
				}
				length = length*10 + int(c-'0')
			}
		case line[13] == ':' && lowerEqual(line[:13], authName):
			if v := bytes.TrimSpace(line[14:]); len(v) == 71 {
				copy(d.bearer[:], v)
				d.hasAuth = true
			}
		case len(line) > 16 && line[15] == ':' && lowerEqual(line[:15], idemName):
			v := bytes.TrimSpace(line[16:])
			if len(v) > 64 {
				return 0, errRequest
			}
			d.keyLen = copy(d.key[:], v)
		}
	}
	if length < 0 || length > 1<<16 {
		return 0, errRequest
	}
	if len(in)-i < length {
		return 0, nil
	}
	d.body = append(d.body[:0], in[i:i+length]...)
	return i + length, nil
}

var idemName = []byte("idempotency-key")

func (d *Draw) auth() bool {
	if !d.hasAuth || string(d.bearer[:7]) != "Bearer " {
		return false
	}
	var token [48]byte
	var sum [32]byte
	if n, err := base64.RawURLEncoding.Decode(token[:], d.bearer[7:]); err != nil || n != 48 || token[0] != d.m.keyID {
		return false
	}
	d.mac.Reset()
	d.mac.Write(token[:16])
	if !hmac.Equal(d.mac.Sum(sum[:0]), token[16:]) {
		return false
	}
	d.player = int64(binary.LittleEndian.Uint64(token[8:]))
	return int64(binary.LittleEndian.Uint64(token[:])>>8) > d.now.Unix()
}

func (d *Draw) fail(status, name string) {
	d.Out = append(d.Out[:0], "HTTP/1.1 "...)
	d.Out = append(d.Out, status...)
	d.Out = append(d.Out, " Error\r\nContent-Type: application/json\r\nContent-Length: "...)
	d.Out = strconv.AppendInt(d.Out, int64(len(name)+12), 10)
	d.Out = append(d.Out, "\r\n\r\n{\"error\":\""...)
	d.Out = append(d.Out, name...)
	d.Out = append(d.Out, "\"}"...)
	d.SQL = d.SQL[:0]
}

func (d *Draw) begin() { d.SQL = append(d.SQL[:0], 0, 0, 0, 0, 3) }
func (d *Draw) end() {
	n := len(d.SQL) - 4
	d.SQL[0], d.SQL[1], d.SQL[2] = byte(n), byte(n>>8), byte(n>>16)
}
func (d *Draw) sql(s string)    { d.SQL = append(d.SQL, s...) }
func (d *Draw) sqlInt(v int64)  { d.SQL = strconv.AppendInt(d.SQL, v, 10) }
func (d *Draw) sqlHex(b []byte) { d.SQL = append(hex.AppendEncode(append(d.SQL, "X'"...), b), '\'') }
func (d *Draw) onceKey(s string) {
	d.sql(s)
	d.sqlInt(d.player)
	d.sql(" AND `idem_key`=")
	d.sqlHex(d.key[:d.keyLen])
}

// Start は処理を始める。SQL が空でなければ、それを送って返事を RX に入れ、Next を呼ぶ。
// SQL が空なら、Out にレスポンスができている。
func (d *Draw) Start(now time.Time) {
	d.now = now
	d.step = 1
	d.RX = d.RX[:0]
	d.Log = d.Log[:0]
	if !d.auth() {
		d.fail("401", "Unauthorized")
		return
	}
	if d.path == 'h' {
		d.begin()
		d.sql("SELECT `name`,`gems` FROM `Player` WHERE `id`=")
		d.sqlInt(d.player)
		d.sql(";SELECT `item_id`,`count` FROM `PlayerItem` WHERE `player_id`=")
		d.sqlInt(d.player)
		d.sql(" ORDER BY `player_id`,`item_id` LIMIT 101")
		d.end()
		return
	}
	if d.keyLen == 0 {
		d.fail("400", "IdempotencyKeyRequired")
		return
	}
	p := parser{b: d.body}
	var banner, count int64
	seen := 0
	p.expect('{')
	for !p.bad {
		key := p.str()
		p.expect(':')
		switch string(key) {
		case "banner_id":
			banner = p.int()
			seen |= 1
		case "count":
			count = p.int()
			seen |= 2
		default:
			p.bad = true
		}
		if !p.accept(',') {
			break
		}
	}
	p.expect('}')
	if p.bad || !p.end() || seen != 3 || banner != int64(int32(banner)) || count != int64(int32(count)) {
		d.fail("400", "BadRequest")
		return
	}
	if count != 1 && count != 10 {
		d.fail("422", "BadCount")
		return
	}
	d.count = int(count)
	d.banner = d.m.Banners[int32(banner)]
	if d.banner == nil {
		d.fail("422", "UnknownBanner")
		return
	}
	if now.Before(d.banner.Starts) || !now.Before(d.banner.Ends) {
		d.fail("422", "BannerClosed")
		return
	}
	d.sha.Reset()
	d.sha.Write(d.body)
	sum := d.sha.Sum(d.request[:0])
	d.sha.Reset()
	d.sha.Write(sum)
	d.sha.Write(drawPath)
	d.sha.Sum(d.request[:0])

	d.begin()
	if EarlyKey {
		d.sql("BEGIN;INSERT INTO `zuno_idempotency` (`player_id`,`idem_key`,`request`,`response`,`log`) VALUES (")
		d.sqlInt(d.player)
		d.sql(",")
		d.sqlHex(d.key[:d.keyLen])
		d.sql(",")
		d.sqlHex(d.request[:])
		d.sql(",'','');")
	} else {
		d.sql("BEGIN;")
	}
	d.sql("SELECT `name`,`gems` FROM `Player` WHERE `id`=")
	d.sqlInt(d.player)
	d.sql(" FOR UPDATE")
	d.end()
}

// EarlyKey は、冪等キーを最初に登録するか。false なら、最後にレスポンスと一緒に入れる。
var EarlyKey = os.Getenv("EARLY_KEY") != ""

var drawPath = []byte("/gacha/draw")

func (d *Draw) head() int {
	d.Out = append(d.Out[:0], okHead...)
	return len(d.Out)
}

func (d *Draw) seal(start int) {
	var tmp [20]byte
	digits := strconv.AppendInt(tmp[:0], int64(len(d.Out)-start), 10)
	copy(d.Out[start-4-len(digits):], digits)
}

// Next は、RX に届いた返事を読んで先へ進む。まだ足りなければ false。
func (d *Draw) Next() bool {
	r := rows{b: d.RX}
	if d.path == 'h' {
		return d.home(&r)
	}
	if d.step == 2 {
		for range 4 {
			r.ok()
		}
		if r.more && !r.bad {
			return false
		}
		if r.bad {
			d.fail("503", "Unavailable")
			d.Log = d.Log[:0]
		}
		d.SQL = d.SQL[:0]
		return true
	}
	r.ok()
	if EarlyKey {
		r.ok()
	}
	r.columns(2)
	row := r.row()
	if row != nil {
		r.packet()
	}
	if r.more && !r.bad {
		return false
	}
	if r.bad || row == nil {
		d.fail("503", "Unavailable")
		return true
	}
	_, row = field(row)
	gems, _ := field(row)
	d.gems = number(gems) - int64(d.count)*int64(d.banner.Cost)
	if d.gems < 0 {
		d.fail("422", "NotEnoughGems")
		return true
	}
	d.RX = d.RX[:0]
	d.step = 2
	d.begin()
	for i := range d.count {
		total := int64(0)
		for _, p := range d.banner.Prizes {
			total += int64(p.Weight)
		}
		roll := int64(d.random(uint64(total)))
		k := 0
		for roll >= int64(d.banner.Prizes[k].Weight) {
			roll -= int64(d.banner.Prizes[k].Weight)
			k++
		}
		item := d.m.Items[d.banner.Prizes[k].ItemID]
		d.items[i] = item
		if i == 0 {
			d.sql("INSERT INTO `PlayerItem` (`player_id`,`item_id`,`count`) VALUES (")
		} else {
			d.sql(",(")
		}
		d.sqlInt(d.player)
		d.sql(",")
		d.sqlInt(int64(item.ID))
		d.sql(",1)")
	}
	d.sql(" AS new ON DUPLICATE KEY UPDATE `count`=`PlayerItem`.`count`+new.`count`;UPDATE `Player` SET `gems`=")
	d.sqlInt(d.gems)
	d.sql(" WHERE `id`=")
	d.sqlInt(d.player)

	log := append(d.Log[:0], `{"event":"GachaDrawn","id":"`...)
	binary.BigEndian.PutUint64(d.id[8:], binary.BigEndian.Uint64(d.id[8:])+1)
	log = hex.AppendEncode(log, d.id[:])
	log = append(log, `","time":"`...)
	log = d.now.AppendFormat(log, "2006-01-02T15:04:05.000000Z")
	log = append(log, `","player":"`...)
	log = strconv.AppendInt(log, d.player, 10)
	log = append(log, `","data":{"banner_id":`...)
	log = strconv.AppendInt(log, int64(d.banner.ID), 10)
	log = append(log, `,"master":"`...)
	log = append(log, d.m.Version...)
	log = append(log, `","count":`...)
	log = strconv.AppendInt(log, int64(d.count), 10)
	log = append(log, `,"gems":`...)
	log = strconv.AppendInt(log, d.gems, 10)
	log = append(log, `,"items":`...)
	log = d.appendItems(log)
	d.Log = append(log, "}}\n"...)

	start := d.head()
	d.Out = append(d.Out, `{"items":`...)
	d.Out = d.appendItems(d.Out)
	d.Out = append(d.Out, `,"gems":`...)
	d.Out = strconv.AppendInt(d.Out, d.gems, 10)
	d.Out = append(d.Out, '}')
	d.seal(start)

	if EarlyKey {
		d.sql(";UPDATE `zuno_idempotency` SET `response`=")
		d.sqlHex(d.Out[start:])
		d.sql(",`log`=")
		d.sqlHex(d.Log)
		d.onceKey(" WHERE `player_id`=")
		d.sql(";COMMIT")
	} else {
		d.sql(";INSERT INTO `zuno_idempotency` (`player_id`,`idem_key`,`request`,`response`,`log`) VALUES (")
		d.sqlInt(d.player)
		d.sql(",")
		d.sqlHex(d.key[:d.keyLen])
		d.sql(",")
		d.sqlHex(d.request[:])
		d.sql(",")
		d.sqlHex(d.Out[start:])
		d.sql(",")
		d.sqlHex(d.Log)
		d.sql(");COMMIT")
	}
	d.end()
	return true
}

func (d *Draw) random(n uint64) uint64 {
	limit := math.MaxUint64 - math.MaxUint64%n
	for {
		if v := d.rng.Uint64(); v < limit {
			return v % n
		}
	}
}

func (d *Draw) appendItems(out []byte) []byte {
	out = append(out, '[')
	for i, it := range d.items[:d.count] {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, `{"id":`...)
		out = strconv.AppendInt(out, int64(it.ID), 10)
		out = append(out, `,"name":"`...)
		out = append(out, it.Name...) // マスターの名前は、読み込んだときに安全だと分かっているものとする
		if it.Rare {
			out = append(out, `","rare":true}`...)
		} else {
			out = append(out, `","rare":false}`...)
		}
	}
	return append(out, ']')
}

func (d *Draw) home(r *rows) bool {
	r.columns(2)
	row := r.row()
	if row != nil {
		r.packet()
	}
	if r.more && !r.bad {
		return false
	}
	d.SQL = d.SQL[:0]
	if r.bad || row == nil {
		d.fail("503", "Unavailable")
		return true
	}
	// 数字は整数に直さず、届いた文字のまま写す。zuno は整数として読み、範囲も確かめてから書く。
	var buf [20]byte
	id := strconv.AppendInt(buf[:0], d.player, 10)
	name, row := field(row)
	gems, _ := field(row)
	start := d.head()
	d.Out = append(d.Out, `{"player":{"id":"`...)
	d.Out = append(d.Out, id...)
	d.Out = append(d.Out, `","name":`...)
	d.Out = appendStr(d.Out, name)
	d.Out = append(d.Out, `,"gems":`...)
	d.Out = append(d.Out, gems...)
	d.Out = append(d.Out, `},"items":[`...)
	r.columns(2)
	first := true
	for row := r.row(); row != nil; row = r.row() {
		if !first {
			d.Out = append(d.Out, ',')
		}
		first = false
		item, row := field(row)
		count, _ := field(row)
		d.Out = append(d.Out, `{"player_id":"`...)
		d.Out = append(d.Out, id...)
		d.Out = append(d.Out, `","item_id":`...)
		d.Out = append(d.Out, item...)
		d.Out = append(d.Out, `,"count":`...)
		d.Out = append(d.Out, count...)
		d.Out = append(d.Out, '}')
	}
	if r.more && !r.bad {
		return false
	}
	if r.bad {
		d.fail("503", "Unavailable")
		return true
	}
	d.Out = append(d.Out, "]}"...)
	d.seal(start)
	return true
}
