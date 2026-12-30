package main

import (
	"fmt"
	"log/slog"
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
			.small {
				font-size: 0.8rem;
				margin-top: 0.5rem;
			}
		</style>
	</head>
	<body>
		<main id="app"><h1>%s</h1><p>%s</p><p class="small">Request ID: %s</p></main>
		<a class="footer-link" href="https://g.tizu.dev/miniinfra">miniinfra</a>
	</body>
</html>
`

func serveProxyError(w http.ResponseWriter, r *http.Request, reqid string, status int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	w.Header().Set("Cache-Control", "no-cache")
	title := http.StatusText(status)
	if title == "OK" {
		title = "miniinfra is up & running!"
	}
	for accept := range strings.SplitSeq(r.Header.Get("Accept")+",text/plain", ",") {
		switch strings.TrimSpace(accept) {
		case "application/json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"message": %q, "details": %q, "reqid": %q}`, title, msg, reqid)
			return
		case "text/html":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(status)
			fmt.Fprintf(w, proxyError, title, title, msg, reqid)
			return
		case "text/plain":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(status)
			fmt.Fprintf(w, "%s\n%s\n\nRequest ID: %s\n", title, msg, reqid)
			return
		}
	}
}

// ServeHTTP proxies requests to the appropriate application.
//
// This method is safe to use even during daemon shutdown as long as the given
// request context gets canceled alongside [Daemon.Run]'s context.
func (d *Daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqid := nanoid()
	slog := slog.With("reqid", reqid, "method", r.Method, "path", r.URL.Path)

	if r.Context().Err() != nil {
		// if instantly canceled, assume daemon is shutting down
		// -> we brand it as the app shutting down as i dont think anyone knows
		//    what a daemon is, and its not like the app is available anyway
		serveProxyError(w, r, reqid, http.StatusServiceUnavailable,
			"The application is currently restarting. Please try again in a moment.")
		return
	}

	if r.URL.Path == "/" {
		slog.Info("serving", "state", "root")
		serveProxyError(w, r, reqid, http.StatusOK,
			"Specify the name of an application to access it.")
		return
	}

	name := strings.SplitN(r.URL.Path, "/", 3)[1]
	cfg := d.config()
	i := slices.IndexFunc(cfg.Apps, func(a *App) bool { return name == a.Name })
	if i != -1 {
		app := cfg.Apps[i]
		state := d.state(app.Name)
		if state.Launching {
			slog.Info("serving", "app", app.Name, "state", "launching", "commit", state.Commit)
			serveProxyError(w, r, reqid, http.StatusServiceUnavailable,
				"%q is currently restarting as part of an update. Please try again in a moment.", app.Name)
			return
		}
		if state.Addr == "" {
			slog.Info("serving", "app", app.Name, "state", "not running")
			serveProxyError(w, r, reqid, http.StatusServiceUnavailable,
				"%q is currently not running. It may have crashed repeatedly or has been stopped, and is not being automatically restarted. Please try again later.", app.Name)
			return
		}
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/"+app.Name)
		r.URL.Host = state.Addr
		rp := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: state.Addr})
		rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Error("serving", "app", app.Name, "state", "proxy error", "err", err)
			serveProxyError(w, r, reqid, http.StatusBadGateway, "%q is currently not responding.", app.Name)
		}
		slog.Info("serving", "app", app.Name, "state", "proxy", "addr", state.Addr)
		rp.ServeHTTP(w, r)
		return
	}

	slog.Info("serving", "state", "not found")
	serveProxyError(w, r, reqid, http.StatusNotFound,
		"The application you requested does not exist.")
}
