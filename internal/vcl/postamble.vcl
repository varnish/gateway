# --- Gateway postamble (runs after user VCL) ---
sub vcl_recv {
    # Deferred pass: ghost sets X-Ghost-Pass instead of calling ctx.set_pass()
    # so that user VCL subroutines get a chance to run first.
    if (req.http.X-Ghost-Pass) {
        unset req.http.X-Ghost-Pass;
        return (pass);
    }
}

sub vcl_backend_response {
    # A background fetch got an error that must not be cached. Storing it, even
    # as hit-for-miss, would hide the stale object that is still in grace, so
    # drop the response instead. Runs after user VCL so that a return (retry)
    # there gets its chance first.
    if (router.keep_stale()) {
        return (abandon);
    }
}

sub vcl_backend_error {
    # Report 504 rather than Varnish's default 503 on routes carrying a timeout.
    # Only status and reason are touched — deliberately no return(deliver) — so
    # builtin.vcl still renders the error body, and a user vcl_backend_error that
    # returns first keeps full control (its return means this never runs).
    #
    # Cannot distinguish a timeout from any other fetch failure on such a route:
    # a refused connection also reports 504. Varnish exposes no failure reason
    # in vcl_backend_error.
    #
    # Any status other than 503 was picked by user VCL with return (error(...)),
    # so leave it alone.
    if (bereq.http.X-Ghost-Timeout && beresp.status == 503) {
        set beresp.status = 504;
        set beresp.reason = "Gateway Timeout";
        set beresp.ttl = 0s;
    }
}

# Varnish 9.1.0 request checks. User definitions precede these defaults.
# A bare return skips the appended built-in body of the same helper.
sub vcl_req_url {
    if (req.method != "CONNECT" && req.url !~ "^/" &&
        !(req.method == "OPTIONS" && req.url == "*")) {
        return (synth(400));
    }
    return;
}

sub vcl_req_host {
    if (req.http.host ~ "[[:upper:]]") {
        set req.http.host = req.http.host.lower();
    }
    if (req.proto == "HTTP/1.1" && req.esi_level == 0 && !req.http.host) {
        return (synth(400));
    }
    return;
}

sub vcl_req_method {
    if (req.method == "GET" || req.method == "HEAD") {
        return;
    }
    if (req.method !~ "^(PUT|POST|TRACE|OPTIONS|DELETE|PATCH|QUERY)$") {
        set req.http.Connection = "close";
        return (synth(501));
    }
    # Defer pass until router.recv() has selected a backend.
    set req.http.X-Ghost-Pass = "true";
    return;
}

sub vcl_req_range {
    if (req.method != "GET") {
        unset req.http.Range;
    }
    return;
}
