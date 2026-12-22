//go:build js && wasm

// Command web is repairplan for the browser. worker.js starts it.
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"syscall/js"

	"github.com/trukhinyuri/repairplan/internal/play"
)

func main() {
	var session *play.Session
	export("open", func(args []js.Value) (any, error) {
		var history io.Reader
		if args[1].Truthy() {
			history = file(args[1])
		}
		s, err := play.Open(file(args[0]), history)
		if err != nil {
			return nil, err
		}
		session = s
		return s.Labels(), nil
	})
	export("run", func(args []js.Value) (any, error) {
		var q play.Request
		if err := json.Unmarshal([]byte(args[0].String()), &q); err != nil {
			return nil, err
		}
		return session.Run(q)
	})
	js.Global().Call("started")
	select {} // the functions work only while main does
}

// export makes a Go function callable from JavaScript. It returns JSON.
func export(name string, f func([]js.Value) (any, error)) {
	js.Global().Set(name, js.FuncOf(func(_ js.Value, args []js.Value) any {
		answer, err := f(args)
		if err != nil {
			answer = map[string]string{"error": err.Error()}
		}
		text, err := json.Marshal(answer)
		if err != nil {
			panic(err) // our own types always encode
		}
		return string(text)
	}))
}

// file copies a Uint8Array.
func file(v js.Value) *bytes.Reader {
	b := make([]byte, v.Length())
	js.CopyBytesToGo(b, v)
	return bytes.NewReader(b)
}
