
## マスターデータが新しくなった。値は新しい版の名前。
signal master_changed(version: String)
## アプリが古すぎて、サーバーに断られた。
signal update_required

## サーバーの場所。最後に / は付けない。
var base_url := "http://localhost:18080"
## ログインの API で受け取ったトークン。入れておくと、必要な API に付けて送る。
var token := ""
## アプリの版。1.4.0 のような形。空なら送らない。
var app_version := ""
## 1 回の通信を待つ秒数。
var timeout := 10.0
## うまくいかないときに、全部で何回まで送るか。
var max_attempts := 4
## 最後に受け取った、マスターデータの版。
var master_version := ""


## 全部の結果に共通する部分。ok が false なら、error に理由の名前が入る。
class ApiResult:
	var ok := false
	## 失敗の理由。NotEnoughGems のようなサーバーの名前か、つながらなければ NetworkError。
	var error := ""
	## HTTP の番号。つながらなければ 0。
	var http_status := 0
	## 送った冪等キー。同じ引数とこのキーでもう一度呼ぶと、続きから安全にやり直せる。
	var idempotency_key := ""


# 1 つの API を呼ぶ。
#
# 返事が届かないとき、サーバーが処理したかどうかは分からない。once (idempotent の API) なら、
# 同じキーで送り直しても 1 回しか実行されないので、自動でやり直す。それ以外の API は、
# サーバーが「実行していない」と答えたときだけやり直す。
func _call_api(path: String, body: Dictionary, r: ApiResult, auth: bool, once: bool, key: String) -> Dictionary:
	var headers := PackedStringArray(["Content-Type: application/json", "Accept-Encoding: zstd"])
	if app_version != "":
		headers.append("App-Version: " + app_version)
	if auth:
		headers.append("Authorization: Bearer " + token)
	if once:
		if key == "":
			key = Crypto.new().generate_random_bytes(16).hex_encode()
		r.idempotency_key = key
		headers.append("Idempotency-Key: " + key)
	var data := JSON.stringify(body).to_utf8_buffer()
	if data.size() >= 1024:
		data = data.compress(FileAccess.COMPRESSION_ZSTD)
		headers.append("Content-Encoding: zstd")

	var wait := 0.5
	for attempt in max_attempts:
		if attempt > 0:
			# 大勢が同時に失敗したとき、送り直しまで同時にならないように、待つ時間をばらけさせる。
			await get_tree().create_timer(wait * randf_range(0.5, 1.5)).timeout
			wait *= 2.0
		var http := HTTPRequest.new()
		http.accept_gzip = false
		http.timeout = timeout
		add_child(http)
		r.error = "NetworkError"
		r.http_status = 0
		if http.request_raw(base_url + path, headers, HTTPClient.METHOD_POST, data) != OK:
			http.queue_free()
			return {}
		var got: Array = await http.request_completed
		http.queue_free()
		if got[0] != HTTPRequest.RESULT_SUCCESS:
			if once or got[0] == HTTPRequest.RESULT_CANT_CONNECT or got[0] == HTTPRequest.RESULT_CANT_RESOLVE:
				continue
			return {}

		r.http_status = got[1]
		var bytes: PackedByteArray = got[3]
		for line: String in got[2]:
			var name := line.get_slice(":", 0).to_lower()
			var value := line.substr(name.length() + 1).strip_edges()
			if name == "content-encoding" and value == "zstd":
				bytes = bytes.decompress(1 << 20, FileAccess.COMPRESSION_ZSTD)
			elif name == "master-version" and value != master_version:
				master_version = value
				master_changed.emit(value)
		var json := JSON.new()
		json.parse(bytes.get_string_from_utf8()) # 途中の機器が、JSON ではない返事をすることもある
		var reply = json.data
		if r.http_status == 200 and reply is Dictionary:
			r.ok = true
			r.error = ""
			return reply
		r.error = "Http%d" % r.http_status
		if reply is Dictionary and reply.get("error") is String:
			r.error = reply["error"]
		if r.http_status == 426:
			update_required.emit()
		var busy := r.error == "Busy" or r.error == "Unavailable"
		if not busy and not (once and r.http_status in [429, 500, 502, 503, 504] and r.error != "Internal"):
			return {}
	return {}
