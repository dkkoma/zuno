package goapi

import (
	"os"
	"runtime/pprof"
	"time"
)

// Profile は、環境変数 CPU_PROFILE があれば、起動から数秒分の記録を取る。PGO に使う。
func Profile() {
	name := os.Getenv("CPU_PROFILE")
	if name == "" {
		return
	}
	f, err := os.Create(name)
	if err != nil {
		panic(err)
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		panic(err)
	}
	go func() {
		time.Sleep(8 * time.Second)
		pprof.StopCPUProfile()
		f.Close()
		os.Stderr.WriteString("profile done\n")
	}()
}
