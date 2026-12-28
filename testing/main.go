package main

import (
	"fmt"
	"net/http"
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

	println("hai :)")
	println(http.ListenAndServe(":80", mux).Error())
}
