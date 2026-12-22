//! Compiled cache policies.
//!
//! ghost.json holds each VarnishCachePolicy once, in `cache_policies`, and
//! routes refer to it by `namespace/name`. Policies are compiled once per
//! reload and shared by every route that names them.
//!
//! `recv()` picks the policy in `vcl_recv` and leaves its name in
//! [`CACHE_POLICY_HEADER`]; the backend side looks the name up in the current
//! config when the response arrives. A reload during a fetch therefore applies
//! the new version of the same policy.

use std::collections::HashMap;
use std::sync::Arc;

use crate::config::{CacheKeyConfig, CachePolicy};
use crate::director::{compile_regex, BypassHeaderCompiled};

/// Request header carrying the policy name from `vcl_recv` to the backend side.
/// `router.backend_fetch()` removes it before the request goes out.
pub const CACHE_POLICY_HEADER: &str = "X-Ghost-Cache-Policy";

/// Compiled policies by `namespace/name`.
pub type CachePolicyMap = HashMap<String, Arc<CompiledCachePolicy>>;

/// A cache policy with its regexes compiled.
#[derive(Debug)]
pub struct CompiledCachePolicy {
    /// `namespace/name` of the VarnishCachePolicy.
    pub name: String,
    pub default_ttl_seconds: Option<u32>,
    pub forced_ttl_seconds: Option<u32>,
    /// `None` leaves Varnish's default_grace; `Some(0)` disables grace.
    pub grace_seconds: Option<u32>,
    /// `None` leaves Varnish's default_keep; `Some(0)` disables keep.
    pub keep_seconds: Option<u32>,
    pub cache_key: Option<CacheKeyConfig>,
    pub bypass_headers: Vec<BypassHeaderCompiled>,
}

impl CompiledCachePolicy {
    fn compile(name: &str, cp: &CachePolicy) -> Result<Self, String> {
        let bypass_headers = cp
            .bypass_headers
            .iter()
            .map(|bh| match &bh.value_regex {
                None => Ok(BypassHeaderCompiled::Present {
                    name: bh.name.clone(),
                }),
                Some(pattern) => Ok(BypassHeaderCompiled::Regex {
                    name: bh.name.clone(),
                    regex: Arc::new(
                        compile_regex(pattern)
                            .map_err(|e| format!("invalid bypass header '{}': {}", bh.name, e))?,
                    ),
                }),
            })
            .collect::<Result<_, String>>()?;
        Ok(Self {
            name: name.to_string(),
            default_ttl_seconds: cp.default_ttl_seconds,
            forced_ttl_seconds: cp.forced_ttl_seconds,
            grace_seconds: cp.grace_seconds,
            keep_seconds: cp.keep_seconds,
            cache_key: cp.cache_key.clone(),
            bypass_headers,
        })
    }
}

/// Compile every policy on its own.
///
/// A policy that does not compile is left out of the map and reported: routes
/// naming it keep routing but are passed. Bypass rules exist to keep requests
/// (e.g. authenticated ones) out of the cache, so when one can't be evaluated,
/// caching nothing is the safe choice.
pub fn compile_cache_policies(
    policies: &HashMap<String, CachePolicy>,
) -> (CachePolicyMap, Vec<String>) {
    let mut compiled = CachePolicyMap::with_capacity(policies.len());
    let mut problems = Vec::new();
    for (name, cp) in policies {
        match CompiledCachePolicy::compile(name, cp) {
            Ok(p) => {
                compiled.insert(name.clone(), Arc::new(p));
            }
            Err(e) => problems.push(format!("ghost: cache policy {}: {}", name, e)),
        }
    }
    (compiled, problems)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn policies(json: serde_json::Value) -> HashMap<String, CachePolicy> {
        serde_json::from_value(json).unwrap()
    }

    #[test]
    fn test_bad_policy_does_not_affect_others() {
        let (compiled, problems) = compile_cache_policies(&policies(serde_json::json!({
            "default/bad": {
                "default_ttl_seconds": 60,
                "bypass_headers": [
                    {"name": "Authorization"},
                    {"name": "Cookie", "value_regex": r"\Qsession\E"}
                ]
            },
            "default/good": {
                "default_ttl_seconds": 60,
                "bypass_headers": [{"name": "Cookie", "value_regex": "session="}]
            }
        })));

        assert!(!compiled.contains_key("default/bad"));
        assert_eq!(compiled["default/good"].bypass_headers.len(), 1);
        assert_eq!(problems.len(), 1);
        assert!(problems[0].contains("default/bad"));
    }
}
