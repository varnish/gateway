vcl 4.1;

import ghost;
import std;

backend dummy { .host = "127.0.0.1"; .port = "80"; }

acl localhost {
    "127.0.0.1";
    "::1";
}

sub vcl_init {
    new router = ghost.ghost_backend("%s");
}

sub vcl_recv {
    # Trust boundary: strip all internal control headers from client input.
    # Ghost and the gateway VCL trust these X-Ghost-*/X-Gateway-* headers, but
    # they are internal signalling only. A client could otherwise spoof them
    # (varnishd appends header slots and readers take the first slot, so a
    # client-supplied copy would win over ours). Unset them unconditionally as
    # the very first thing, before any routing or ghost producer runs. VCL has
    # no wildcard unset, so every name is enumerated explicitly.
    unset req.http.X-Ghost-Pass;
    unset req.http.X-Ghost-Cache-Policy;
    unset req.http.X-Ghost-Cache-Key-Extra;
    unset req.http.X-Ghost-Timeout;
    unset req.http.X-Ghost-Filter-Context;
    unset req.http.X-Ghost-Redirect-Config;
    unset req.http.X-Ghost-Error;
    unset req.http.X-Ghost-VCL-Slot;
    unset req.http.X-Gateway-Listener;
    unset req.http.X-Gateway-Route;

    # Handle reload endpoint (localhost only)
    if (req.url == "/.varnish-ghost/reload" && client.ip ~ localhost) {
        if (router.reload()) {
            return (synth(200, "OK"));
        } else {
            set req.http.X-Ghost-Error = router.last_error();
            return (synth(500, "Reload failed"));
        }
    }

    # Cache invalidation: PURGE removes a single cached object by exact URL.
    # Chaperone sends: PURGE /path HTTP/1.1 \n Host: example.com
    # Only handles localhost requests; non-localhost PURGE falls through to user VCL.
    if (req.method == "PURGE" && client.ip ~ localhost) {
        return (purge);
    }

    # Cache invalidation: BAN invalidates objects matching a URL regex.
    # Chaperone sends: BAN /pattern.* HTTP/1.1 \n Host: example.com
    # Uses ban lurker friendly expressions (obj.http.*) for background cleanup.
    # Only handles localhost requests; non-localhost BAN falls through to user VCL.
    #
    # std.ban() takes a single string with no escaping mechanism, so req.http.host
    # and req.url are concatenated raw into the ban expression below. This is safe
    # ONLY because the request originates from the chaperone, which validates the
    # VarnishCacheInvalidation spec before issuing the BAN (see
    # validateInvalidationSpec in internal/invalidation/watcher.go): the hostname
    # must be an RFC 1123 hostname (no whitespace, quotes or '&') and every path
    # must start with '/' and contain no whitespace or quotes. Those constraints
    # make it impossible for either value to inject additional ban conditions
    # (e.g. a trailing "&& ..." that would flush unrelated vhosts). The BAN method
    # is further restricted to localhost above. Do not relax this validation
    # without revisiting the injection surface here.
    if (req.method == "BAN" && client.ip ~ localhost) {
        if (std.ban("obj.http.x-cache-host == " + req.http.host +
                     " && obj.http.x-cache-url ~ " + req.url)) {
            return (synth(200, "Ban added"));
        } else {
            return (synth(400, std.ban_error()));
        }
    }

    # Run request checks before routing, even when the postamble will pass.
    call vcl_req_url;
    call vcl_req_host;
    call vcl_req_method;
    call vcl_req_range;

    # Route request using ghost (listener-aware).
    # Ghost sets X-Ghost-Pass to defer the return(pass) decision to the
    # postamble vcl_recv so that user VCL concatenated between preamble and
    # postamble gets a chance to run.
    set req.backend_hint = router.recv();
    # {{ROUTE_VCL_DISPATCH}}
}

sub vcl_hash {
    # Additional cache key data from cache policy
    if (req.http.X-Ghost-Cache-Key-Extra) {
        hash_data(req.http.X-Ghost-Cache-Key-Extra);
        unset req.http.X-Ghost-Cache-Key-Extra;
    }
}

sub vcl_synth {
    # Surface ghost reload errors to chaperone via header
    if (req.url == "/.varnish-ghost/reload") {
        if (req.http.X-Ghost-Error) {
            set resp.http.x-ghost-error = req.http.X-Ghost-Error;
        }
    }
}

sub vcl_backend_fetch {
    # Clean up internal headers before sending to backend.
    # router.backend_fetch() takes X-Ghost-Cache-Policy off bereq and remembers
    # it for router.backend_response().
    router.backend_fetch();
    unset bereq.http.X-Ghost-Pass;
    # Route VCL slot signal. The master consumes it in the dispatch block, but
    # a route VCL runs ghost again (which sets it again) with no dispatch.
    unset bereq.http.X-Ghost-VCL-Slot;

    # Per-route timeout. Ghost sets X-Ghost-Timeout in vcl_recv because backends
    # are pooled by address:port and cannot carry per-route timeouts themselves.
    #
    # Deliberately NOT unset here: it must survive the fetch so the postamble
    # vcl_backend_error can tell a timed-out route apart from an ordinary 503.
    #
    # connect_timeout is included so an unreachable pod fails inside the route's
    # budget instead of varnishd's 3.5s global. Gateway API scopes backendRequest
    # to after request headers are sent, but the bound users want is their own
    # wall-clock wait.
    #
    # Each std.duration() fallback is that parameter's varnishd default, never 0s:
    # a malformed value must not become "time out immediately".
    # NB: between_bytes bounds the gap between body bytes, not the total --
    # a slow drip still streams forever, and SSE on a timed-out route gets cut.
    if (bereq.http.X-Ghost-Timeout) {
        set bereq.connect_timeout = std.duration(bereq.http.X-Ghost-Timeout, 3.5s);
        set bereq.first_byte_timeout = std.duration(bereq.http.X-Ghost-Timeout, 60s);
        set bereq.between_bytes_timeout = std.duration(bereq.http.X-Ghost-Timeout, 60s);
    }
}

sub vcl_pipe {
    # Piped requests skip vcl_backend_fetch and vcl_backend_response, so the
    # internal control headers set by ghost in vcl_recv would reach the origin.
    # Strip them here. Deliberately no return statement: user VCL appended
    # after this must still run.
    unset bereq.http.X-Ghost-Pass;
    unset bereq.http.X-Ghost-VCL-Slot;
    unset bereq.http.X-Ghost-Timeout;
    unset bereq.http.X-Ghost-Cache-Policy;
    unset bereq.http.X-Ghost-Cache-Key-Extra;
    unset bereq.http.X-Ghost-Filter-Context;
    unset bereq.http.X-Ghost-Redirect-Config;
    unset bereq.http.X-Ghost-Error;
}

sub vcl_backend_response {
    # Store host and URL on cached object for ban lurker.
    # The ban expression matches against these headers for efficient background invalidation.
    set beresp.http.x-cache-host = bereq.http.host;
    set beresp.http.x-cache-url = bereq.url;

    # Copy filter context from req to beresp for vcl_deliver
    if (bereq.http.X-Ghost-Filter-Context) {
        set beresp.http.X-Ghost-Filter-Context = bereq.http.X-Ghost-Filter-Context;
    }

    # Apply the cache policy: TTL, grace and keep. No return, so user VCL still
    # runs and can override the result.
    router.backend_response();

    # X-Ghost-Timeout stays on bereq: after a return (retry) in user VCL,
    # vcl_backend_fetch needs it again to set the timeouts of the next attempt.
}

sub vcl_deliver {
    ghost.deliver();
    # Strip ban lurker headers from client responses
    unset resp.http.x-cache-host;
    unset resp.http.x-cache-url;
}

# --- User VCL concatenated below ---
