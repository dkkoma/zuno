// Package runtime は、zuno で書いたランタイムのソースを持つ。
package runtime

import _ "embed"

// Core は全てのプログラムに、残りは api のあるプログラムに入る。
var (
	//go:embed core.zn
	Core string
	//go:embed json.zn
	JSON string
	//go:embed log.zn
	Log string
	//go:embed crypto.zn
	Crypto string
	//go:embed zstd.zn
	Zstd string
	//go:embed time.zn
	Time string
	//go:embed master.zn
	Master string
	//go:embed rsa.zn
	RSA string
	//go:embed mysql.zn
	MySQL string
	//go:embed worker.zn
	Worker string
	//go:embed server.zn
	Server string
)
