package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	time.Sleep(5 * time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Path: %s", r.URL.Path)
	})
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "waowee!!")
	})

	crash := make(chan struct{})
	mux.HandleFunc("/crash", func(w http.ResponseWriter, r *http.Request) { close(crash) })
	go func() {
		<-crash
		panic("crash")
	}()

	mux.HandleFunc("/env", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s", os.Environ())
	})

	mux.HandleFunc("/eat/ram", func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 0)
		for {
			b = append(b, make([]byte, 1024*1024*1024)...)
		}
	})
	mux.HandleFunc("/eat/cpu", func(w http.ResponseWriter, r *http.Request) {
		fn := func() {
			for i := 0; ; i++ {
				_ = i * i
			}
		}
		for range 1000 {
			go fn()
		}
	})

	println("hai :)")
	println(http.ListenAndServe(":80", mux).Error())
}
