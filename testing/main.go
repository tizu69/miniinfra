package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hello World: %s", r.URL.Path)
	})
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hello World")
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
			for {
				for i := range 1000000000 {
					_ = i * i
				}
			}
		}
		for range 1000 {
			go fn()
		}
	})

	println("hai :)")
	println(http.ListenAndServe(":80", mux).Error())
}
