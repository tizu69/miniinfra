package main

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
)

const proxyError = `
<html>
	<head>
		<title>%s</title>
		<meta name="viewport" content="width=device-width, initial-scale=1">
		<meta charset="utf-8">
		<meta http-equiv="refresh" content="10">
		<style>
			:root {
				color-scheme: dark;
				background-color: #11111b;
				color: #cdd6f4;
			}
			body {
				font-family: sans-serif;
				margin: 0;
				padding: 0 1rem;
				display: flex;
				justify-content: center;
				align-items: center;
				height: 100dvh;
			}
			#app {
				max-width: 600px;
				padding: 2rem;
				border-radius: 0.5rem;
				background-color: #1e1e2e;
			}
			h1, p {
				margin: 0;
				padding: 0;
			}
			h1 {
				font-size: 1.25rem;
				margin-bottom: 0.5rem;
			}
			.footer-link {
				color: #89b4fa;
				position: fixed;
				bottom: 1rem;
				left: 50%%;
				transform: translateX(-50%%);
				font-size: 0.8rem;
			}
		</style>
	</head>
	<body>
		<main id="app"><h1>%s</h1><p>%s</p></main>
		<a class="footer-link" href="https://g.tizu.dev/miniinfra">miniinfra</a>
	</body>
</html>
`

func serveProxyError(w http.ResponseWriter, r *http.Request, status int, title, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	w.Header().Set("Cache-Control", "no-cache")
	for accept := range strings.SplitSeq(r.Header.Get("Accept")+",text/plain", ",") {
		switch strings.TrimSpace(accept) {
		case "application/json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"message": %q, "details": %q}`, title, msg)
			return
		case "text/html":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(status)
			fmt.Fprintf(w, proxyError, title, title, msg)
			return
		case "text/plain":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(status)
			fmt.Fprintf(w, "%s: %s\n", title, msg)
			return
		}
	}
}

func (d *Daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		serveProxyError(w, r, http.StatusOK, "miniinfra is working",
			"Specify a service name to access it.")
		return
	}

	name := strings.SplitN(r.URL.Path, "/", 3)[1]
	i := slices.IndexFunc(d.apps, func(a *App) bool { return name == a.Name })
	if i != -1 {
		if d.apps[i].launching {
			serveProxyError(w, r, http.StatusServiceUnavailable, "Service unavailable",
				"%q is currently starting up. Please try again in a moment.", d.apps[i].Name)
			return
		}
		if d.apps[i].hostaddr == "" {
			serveProxyError(w, r, http.StatusServiceUnavailable, "Service unavailable",
				"%q is currently not running. It may have crashed repeatedly or has been stopped, and is not being automatically restarted. Please try again later.", d.apps[i].Name)
			return
		}
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/"+d.apps[i].Name)
		r.URL.Host = d.apps[i].hostaddr
		httputil.NewSingleHostReverseProxy(&url.URL{
			Scheme: "http", Host: d.apps[i].hostaddr,
		}).ServeHTTP(w, r)
		return
	}

	serveProxyError(w, r, http.StatusNotFound, "Service not found!",
		"The application or service you requested does not exist.")
}
