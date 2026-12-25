//! Ghost VMOD - Gateway API routing for Varnish.
//!
//! Routes requests by hostname and path to weighted backends using Varnish
//! native directors. Configuration is hot-reloaded from `ghost.json` without
//! restarting Varnish. See `README.md` for architecture details.

use std::ffi::CStr;
use std::path::PathBuf;
use std::sync::Arc;

use varnish::ffi::{vrt_ctx, vtim_dur, VCL_BACKEND, VCL_BOOL, VCL_DURATION, VCL_INT, VCL_STRING};
use varnish::vcl::{Ctx, Director, StrOrBytes, VclError};

// Declared in vrt_obj.h but not included in varnish-rs bindings. These are the
// functions VCC emits for reading and setting the VCL variables they are named
// after, and have the same context requirements.
unsafe extern "C" {
    /// Name of the Varnish listener socket (e.g., "http-80") for the current request.
    fn VRT_r_local_socket(ctx: *const vrt_ctx) -> VCL_STRING;
    fn VRT_r_bereq_is_bgfetch(ctx: *const vrt_ctx) -> VCL_BOOL;
    fn VRT_r_beresp_backend(ctx: *const vrt_ctx) -> VCL_BACKEND;
    fn VRT_r_beresp_status(ctx: *const vrt_ctx) -> VCL_INT;
    fn VRT_r_beresp_uncacheable(ctx: *const vrt_ctx) -> VCL_BOOL;
    fn VRT_l_beresp_ttl(ctx: *const vrt_ctx, d: VCL_DURATION);
    fn VRT_l_beresp_grace(ctx: *const vrt_ctx, d: VCL_DURATION);
    fn VRT_l_beresp_keep(ctx: *const vrt_ctx, d: VCL_DURATION);
}

/// Whole seconds as a `VCL_DURATION`.
fn seconds(s: u32) -> VCL_DURATION {
    VCL_DURATION(vtim_dur(f64::from(s)))
}

/// Keep the response out of the cache.
///
/// With a zero TTL, builtin.vcl turns it into a hit-for-miss object once user VCL
/// has run. Setting `beresp.uncacheable` here instead could not be undone: after
/// a `return (retry)` in user VCL, the retried response would be uncacheable too.
///
/// # Safety
///
/// `ctx` must be the context of a vcl_backend_response call.
unsafe fn set_uncacheable(ctx: *const vrt_ctx) {
    VRT_l_beresp_ttl(ctx, seconds(0));
    VRT_l_beresp_grace(ctx, seconds(0));
    VRT_l_beresp_keep(ctx, seconds(0));
}

/// State shared by the router's methods within one backend task.
#[derive(Default)]
pub struct BackendTask {
    /// Cache policy name taken off `X-Ghost-Cache-Policy`.
    cache_policy: Option<String>,
    /// Result of `keep_stale()` for the current response.
    keep_stale: bool,
}

/// Get the local socket name from the Varnish context.
/// Returns `None` in backend context where the session isn't available.
fn local_socket<'a>(ctx: &'a Ctx<'a>) -> Option<&'a str> {
    let raw = unsafe { VRT_r_local_socket(ctx.raw) };
    let cstr = <Option<&CStr>>::from(raw)?;
    let s = cstr.to_str().ok()?;
    if s.is_empty() {
        None
    } else {
        Some(s)
    }
}

mod backend_pool;
mod ban;
mod cache_policy;
mod config;
mod director;
mod external_backend;
pub mod format;
mod internal_error_backend;
mod not_found_backend;
mod redirect_backend;
mod stats;
mod sync_wrapper;
mod vhost_director;

use backend_pool::BackendPool;
use cache_policy::{CachePolicyMap, Decision, Ttl, CACHE_POLICY_HEADER};
use config::ResponseHeaderFilter;
use director::{GhostDirector, GhostDirectorBundle, SharedGhostDirector};
use internal_error_backend::{InternalErrorBackend, InternalErrorBody};
use not_found_backend::{NotFoundBackend, NotFoundBody};
use redirect_backend::{RedirectBackend, RedirectBody};

/// Header name for passing matched route filters to vcl_deliver
const FILTER_CONTEXT_HEADER: &str = "X-Ghost-Filter-Context";

// Run VTC tests
varnish::run_vtc_tests!("tests/*.vtc");

// Fails loudly when those tests would load a VMOD older than this source.
#[cfg(test)]
mod vtc_guard;

/// The ghost backend - wraps our director
#[allow(non_camel_case_types)]
pub struct ghost_backend {
    director: Director<SharedGhostDirector>,
    ghost_director: Arc<GhostDirector>,
    // Keep not_found_backend alive for the lifetime of this ghost_backend
    _not_found_backend: varnish::vcl::Backend<NotFoundBackend, NotFoundBody>,
    // Keep redirect_backend alive for the lifetime of this ghost_backend
    _redirect_backend: varnish::vcl::Backend<RedirectBackend, RedirectBody>,
    // Kept alive for the lifetime of this ghost_backend, and compared against
    // beresp.backend to recognise the "no backends" 500
    internal_error_backend: varnish::vcl::Backend<InternalErrorBackend, InternalErrorBody>,
}

/// Ghost VMOD - Gateway API routing for Varnish.
///
/// Routes requests by hostname and path to weighted backends using Varnish native
/// directors. Configuration is hot-reloaded from `ghost.json` without restarting Varnish.
/// See `README.md` for VCL usage examples.
#[varnish::vmod(docs = "API.md")]
mod ghost {
    use super::*;

    /// Pre-routing hook for `vcl_recv`. Currently a no-op, reserved for future use.
    #[allow(unused_variables)]
    pub fn recv(ctx: &Ctx) -> Option<String> {
        // Placeholder for future URL rewriting logic
        None
    }

    /// Deliver hook for response header modification.
    ///
    /// Call this in `vcl_deliver` to apply ResponseHeaderModifier filters.
    /// Reads filter context from response headers (copied from bereq in vcl_backend_response).
    pub fn deliver(ctx: &mut Ctx) {
        // Get mutable response for both reading and modifying
        let resp = match ctx.http_resp.as_mut() {
            Some(r) => r,
            None => return,
        };

        // Read filter context from response header
        let filter_json = match resp.header(FILTER_CONTEXT_HEADER) {
            Some(StrOrBytes::Utf8(s)) => s.to_string(),
            Some(StrOrBytes::Bytes(b)) => match std::str::from_utf8(b) {
                Ok(s) => s.to_string(),
                Err(_) => return,
            },
            None => return,
        };

        // Remove filter context header (internal only, don't leak to client)
        resp.unset_header(FILTER_CONTEXT_HEADER);

        // Deserialize filter
        let filter: ResponseHeaderFilter = match serde_json::from_str(&filter_json) {
            Ok(f) => f,
            Err(_) => return,
        };

        // Remove headers
        for name in &filter.remove {
            resp.unset_header(name);
        }

        // Set headers — must unset first since set_header() appends
        for action in &filter.set {
            resp.unset_header(&action.name);
            let _ = resp.set_header(&action.name, &action.value);
        }

        // Add headers (appends to existing value per Gateway API spec)
        // Must unset+set to avoid duplicate header slots
        for action in &filter.add {
            match resp.header(&action.name) {
                Some(existing) => {
                    let existing_str = match existing {
                        StrOrBytes::Utf8(s) => s.to_string(),
                        StrOrBytes::Bytes(b) => String::from_utf8_lossy(b).to_string(),
                    };
                    let combined = format!("{},{}", existing_str, action.value);
                    resp.unset_header(&action.name);
                    let _ = resp.set_header(&action.name, &combined);
                }
                None => {
                    let _ = resp.set_header(&action.name, &action.value);
                }
            }
        }
    }

    /// Ban cached objects by host and URL regex.
    ///
    /// Matches the `x-cache-host` and `x-cache-url` headers that the gateway
    /// preamble stores on every object. Returns an empty string on success and
    /// the error message on failure, such as an invalid regex.
    pub fn ban(host: &str, url_pattern: &str) -> String {
        crate::ban::ban(host, url_pattern).err().unwrap_or_default()
    }

    /// Ghost backend object for request routing.
    ///
    /// Routes requests to upstream servers based on the Host header and loaded
    /// configuration. Performs weighted random backend selection per-vhost.
    impl ghost_backend {
        /// Create a new ghost backend instance reading `config_path`.
        ///
        /// If the config file (ghost.json) already exists on disk, routing
        /// state is loaded immediately. Otherwise the director starts empty and
        /// backends are populated on the first `reload()` from chaperone.
        ///
        /// The path is per-instance rather than process-global: a VMOD `.so` is
        /// `dlopen`ed once per process, so several VCLs importing ghost share
        /// all statics, and a single global config path would be whatever the
        /// most recently loaded VCL happened to set.
        // varnish-macros 0.7.0 derives the VCL object type name from the
        // constructor's function name, so it must be `ghost_backend` to keep the
        // `new router = ghost.ghost_backend(...)` VCL API. That intentionally
        // matches the type name, which the self_named_constructors lint flags.
        #[allow(clippy::self_named_constructors)]
        pub fn ghost_backend(
            ctx: &mut Ctx,
            #[vcl_name] name: &str,
            config_path: &str,
        ) -> Result<Self, VclError> {
            let config_path = PathBuf::from(config_path);

            // Start with empty routing state
            use std::collections::HashMap;
            let empty_directors = director::VhostDirectorMap {
                exact: HashMap::new(),
                wildcards: Vec::new(),
                cache_policies: CachePolicyMap::new(),
            };
            let backend_pool = BackendPool::new();

            let GhostDirectorBundle {
                director: ghost_director_impl,
                not_found: not_found_backend,
                redirect: redirect_backend,
                internal_error: internal_error_backend,
            } = GhostDirectorBundle::new(
                ctx,
                Arc::new(empty_directors),
                backend_pool,
                config_path,
            )?;

            // Pre-load config if the file already exists on disk.
            // On initial startup the file won't exist yet (chaperone hasn't
            // generated it), so reload() returns an empty config — same as before.
            // On VCL reload the file is already populated, so we get routing
            // state immediately with no empty window between vcl.use and the
            // next ghost reload from chaperone.
            if let Err(e) = ghost_director_impl.reload(ctx) {
                // Non-fatal: chaperone will trigger reload once ghost.json is ready
                ctx.log(
                    varnish::vcl::LogTag::Error,
                    format!("ghost init: pre-load skipped: {}", e),
                );
            }

            let ghost_director = Arc::new(ghost_director_impl);
            let shared_director = SharedGhostDirector(Arc::clone(&ghost_director));
            let director = Director::new(ctx, "ghost", name, shared_director)?;

            Ok(ghost_backend {
                director,
                ghost_director,
                _not_found_backend: not_found_backend,
                _redirect_backend: redirect_backend,
                internal_error_backend,
            })
        }

        /// Route the request in `vcl_recv` context.
        ///
        /// Performs full routing (hostname -> vhost -> route -> backend) using
        /// `req` headers and `local.socket` for listener-aware routing.
        /// Returns a concrete backend, not a director.
        /// Sets `X-Gateway-Listener` and `X-Gateway-Route` headers on the request,
        /// plus `X-Ghost-VCL-Slot` when the matched route has a VCL slot.
        ///
        /// # Safety
        ///
        /// Must be called from VCL context with a valid `Ctx` that has an active
        /// client request (`http_req`). The returned `VCL_BACKEND` pointer is only
        /// valid for the lifetime of the current VCL transaction.
        pub unsafe fn recv(&self, ctx: &mut Ctx) -> VCL_BACKEND {
            // Pick up a reload that the active VCL's instance handled. No-op
            // unless this instance lives in a VCL the reload endpoint cannot
            // reach (a labelled per-route VCL).
            self.ghost_director.sync(ctx);

            // Copy listener to owned String to avoid borrow conflict:
            // local_socket() borrows ctx immutably, http_req.as_mut() needs mutable.
            let listener_owned = local_socket(ctx).map(|s| s.to_string());
            let fallback = self.director.as_ref().vcl_ptr();

            let req = match ctx.http_req.as_mut() {
                Some(r) => r,
                None => return fallback,
            };

            let result = self
                .ghost_director
                .route_request(req, listener_owned.as_deref());
            for (tag, msg) in result.log_msgs {
                ctx.log(tag, &msg);
            }

            // Signal pass via header instead of ctx.set_pass() so that
            // user VCL concatenated after the preamble vcl_recv still runs.
            // The postamble vcl_recv checks this header and calls return(pass).
            if result.pass {
                if let Some(req) = ctx.http_req.as_mut() {
                    // Must unset first since set_header() appends a header slot.
                    req.unset_header("X-Ghost-Pass");
                    let _ = req.set_header("X-Ghost-Pass", "true");
                }
            }

            // Set X-Gateway-Listener and X-Gateway-Route headers for user VCL
            // Re-borrow req from ctx since the previous borrow ended after route_request.
            // Must unset first since set_header() appends a header slot.
            if let Some(req) = ctx.http_req.as_mut() {
                if let Some(ref listener) = listener_owned {
                    req.unset_header("X-Gateway-Listener");
                    let _ = req.set_header("X-Gateway-Listener", listener);
                }
                if let Some(ref name) = result.route_name {
                    req.unset_header("X-Gateway-Route");
                    let _ = req.set_header("X-Gateway-Route", name);
                }
                if let Some(slot) = result.vcl_slot {
                    req.unset_header("X-Ghost-VCL-Slot");
                    let _ = req.set_header("X-Ghost-VCL-Slot", &slot.to_string());
                }
            }

            match result.backend {
                Some(backend_ref) => backend_ref.vcl_ptr(),
                None => fallback,
            }
        }

        /// Get the VCL backend (director) for use in `vcl_backend_fetch`.
        ///
        /// Returns the ghost director which resolves backends in backend
        /// context. For listener-aware routing, use `recv()` in `vcl_recv` instead.
        /// Cache policies are only applied to requests routed by `recv()`.
        ///
        /// # Safety
        ///
        /// Must be called from VCL context. The returned `VCL_BACKEND` pointer is
        /// only valid for the lifetime of the current VCL transaction.
        pub unsafe fn backend(&self) -> VCL_BACKEND {
            self.director.as_ref().vcl_ptr()
        }

        /// Take the cache policy name off the backend request.
        ///
        /// Call this in `vcl_backend_fetch`. Moves `X-Ghost-Cache-Policy`, set by
        /// `recv()`, into storage that lives as long as the backend task, so the
        /// header does not reach the origin and `backend_response()` still finds
        /// the policy after a `return (retry)`.
        #[restrict(vcl_backend_fetch)]
        pub fn backend_fetch(
            &self,
            ctx: &mut Ctx,
            #[shared_per_task] task: &mut Option<Box<BackendTask>>,
        ) {
            let Some(bereq) = ctx.http_bereq.as_mut() else {
                return;
            };
            // Absent on a retry: keep what the first attempt stored.
            let Some(StrOrBytes::Utf8(name)) = bereq.header(CACHE_POLICY_HEADER) else {
                return;
            };
            task.get_or_insert_with(Default::default).cache_policy = Some(name.to_string());
            bereq.unset_header(CACHE_POLICY_HEADER);
        }

        /// Apply the cache policy to the backend response.
        ///
        /// Call this once in `vcl_backend_response`, with `backend_fetch()` called in
        /// `vcl_backend_fetch`. The gateway preamble does both; user VCL must not.
        /// Sets `beresp.ttl`, `beresp.grace` and `beresp.keep`; all are zero for a
        /// response that must not be cached. Does nothing for passed requests and for responses generated by ghost.
        #[restrict(vcl_backend_response)]
        pub fn backend_response(
            &self,
            ctx: &mut Ctx,
            #[shared_per_task] task: &mut Option<Box<BackendTask>>,
        ) {
            let task = task.get_or_insert_with(Default::default);
            task.keep_stale = false; // may be left over from before a retry

            // SAFETY (all VRT calls below): the `restrict` attribute guarantees a
            // vcl_backend_response context, which is what these functions need.
            let raw: *const vrt_ctx = ctx.raw;
            let (status, is_bgfetch, backend) = unsafe {
                (
                    VRT_r_beresp_status(raw).0,
                    VRT_r_bereq_is_bgfetch(raw).into(),
                    VRT_r_beresp_backend(raw),
                )
            };

            // Ghost's own "no backends" 500. recv() named no policy for it.
            let no_backends = unsafe { self.internal_error_backend.as_ref().vcl_ptr() };
            if backend.0 == no_backends.0 {
                task.keep_stale = is_bgfetch;
                return;
            }

            let Some(name) = task.cache_policy.as_deref() else {
                return;
            };

            // A pass, whoever decided it (ghost, a bypass header or user VCL). The
            // response goes to one client, and must keep e.g. its Set-Cookie.
            if unsafe { VRT_r_beresp_uncacheable(raw) }.into() {
                return;
            }

            let Some(policy) = self.ghost_director.cache_policy(name) else {
                // The policy was removed while the request was in flight, so the
                // route is no longer cached.
                unsafe { set_uncacheable(raw) };
                return;
            };

            let Some(beresp) = ctx.http_beresp.as_mut() else {
                return;
            };

            let status_code = u16::try_from(status).unwrap_or(0);
            let settings = match policy.decide(status_code, |h| h.matches(beresp)) {
                Decision::Cache(settings) => settings,
                Decision::Uncacheable => {
                    task.keep_stale = is_bgfetch && status >= 500;
                    unsafe { set_uncacheable(raw) };
                    return;
                }
            };

            match settings.ttl {
                Some(Ttl::Forced(ttl)) => {
                    unsafe { VRT_l_beresp_ttl(raw, seconds(ttl)) };
                    beresp.unset_header("Set-Cookie");
                    beresp.unset_header("Cache-Control");
                    beresp.unset_header("Expires");
                }
                Some(Ttl::Default(ttl)) if beresp.header("Cache-Control").is_none() => {
                    unsafe { VRT_l_beresp_ttl(raw, seconds(ttl)) };
                }
                _ => {}
            }
            if let Some(grace) = settings.grace {
                unsafe { VRT_l_beresp_grace(raw, seconds(grace)) };
            }
            if let Some(keep) = settings.keep {
                unsafe { VRT_l_beresp_keep(raw, seconds(keep)) };
            }
        }

        /// Whether to drop this response and keep serving the stale object.
        ///
        /// True for a background fetch that got ghost's "no backends" 500, or a 5xx
        /// that the cache policy marks uncacheable. Storing either would replace the
        /// object still in grace, and clients would get the error. The gateway
        /// postamble calls this after user VCL and does `return (abandon)`.
        #[restrict(vcl_backend_response)]
        pub fn keep_stale(&self, #[shared_per_task] task: &mut Option<Box<BackendTask>>) -> bool {
            task.as_ref().is_some_and(|t| t.keep_stale)
        }

        /// Reload the configuration from disk.
        ///
        /// Reads `ghost.json`, builds new routing state, and atomically swaps it in.
        /// Existing backends are preserved for connection reuse.
        /// Returns `true` on success, `false` on failure (see `last_error()`).
        ///
        /// Any ghost instance in another loaded VCL picks the new config up on
        /// its own next request — this endpoint only ever runs in the active
        /// VCL, so it cannot reload them directly.
        pub fn reload(&self, ctx: &mut Ctx) -> bool {
            self.ghost_director.reload_and_publish(ctx).is_ok()
        }

        /// Get the last reload error message, or empty string if no error.
        pub fn last_error(&self) -> String {
            self.ghost_director.last_error().unwrap_or_default()
        }
    }
}

#[cfg(test)]
mod test_stubs {
    //! Stub libvarnishd symbols for `cargo test --lib`.
    //!
    //! `VRT_DelDirector`, `VRT_delete_backend`, `VRT_Assign_Backend` and `BAN_*`
    //! live in libvarnishd (linked into the `varnishd` executable), not in
    //! libvarnishapi (what we link against at compile time). The production
    //! cdylib leaves them undefined and the host varnishd resolves them at
    //! dlopen time. The unit-test binary has no varnishd around it, but
    //! Rust's monomorphization still pulls `Arc<NativeBackend>::drop_slow`
    //! (and its references to these symbols) into the test binary even
    //! when no test actually exercises the Drop path. We provide no-op
    //! stubs here so the link succeeds; they're never invoked at runtime.
    //!
    //! Doing this in Rust under `#[cfg(test)]` instead of via a C file
    //! linked by `build.rs` matters: a C stub linked into every build
    //! (the previous approach) also ended up in the cdylib, shadowed the
    //! real libvarnishd symbols at dlopen, turned every backend release
    //! into a no-op, and crashed `vcl_KillBackends()` on the first
    //! VCL discard.
    use std::ffi::{c_char, c_void};

    #[no_mangle]
    pub unsafe extern "C" fn VRT_DelDirector(_bp: *mut *const c_void) {}

    /// Varnish Enterprise's counterpart of `VRT_DelDirector`.
    #[cfg(varnish_enterprise)]
    #[no_mangle]
    pub unsafe extern "C" fn VCL_DelDirector(_dir: *mut c_void) {}

    #[no_mangle]
    pub unsafe extern "C" fn VRT_delete_backend(_ctx: *const c_void, _bp: *mut *const c_void) {}

    #[no_mangle]
    pub unsafe extern "C" fn VRT_Assign_Backend(_dst: *mut *const c_void, _src: *const c_void) {}

    #[no_mangle]
    pub unsafe extern "C" fn BAN_Build() -> *mut c_void {
        std::ptr::null_mut()
    }

    #[no_mangle]
    pub unsafe extern "C" fn BAN_AddTest(
        _ban: *mut c_void,
        _field: *const c_char,
        _oper: *const c_char,
        _value: *const c_char,
    ) -> *const c_char {
        std::ptr::null()
    }

    #[no_mangle]
    pub unsafe extern "C" fn BAN_Commit(_ban: *mut c_void) -> *const c_char {
        std::ptr::null()
    }

    #[no_mangle]
    pub unsafe extern "C" fn BAN_Abandon(_ban: *mut c_void) {}
}
