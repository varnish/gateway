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

use crate::config::{CacheKeyConfig, CacheOverride, CachePolicy, StatusRange};
use crate::director::{compile_regex, BypassHeaderCompiled, HeaderMatchCompiled};

/// Request header carrying the policy name from `vcl_recv` to the backend side.
/// `router.backend_fetch()` removes it before the request goes out.
pub const CACHE_POLICY_HEADER: &str = "X-Ghost-Cache-Policy";

/// Compiled policies by `namespace/name`.
pub type CachePolicyMap = HashMap<String, Arc<CompiledCachePolicy>>;

/// How the TTL of a response is set.
#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Ttl {
    /// Seconds, used when the origin sends no Cache-Control.
    Default(u32),
    /// Seconds, whatever the origin sends.
    Forced(u32),
}

impl Ttl {
    fn from_config(default: Option<u32>, forced: Option<u32>) -> Option<Self> {
        forced.map(Ttl::Forced).or(default.map(Ttl::Default))
    }
}

/// Cache settings for one response.
#[derive(Debug, Clone, Copy, PartialEq)]
pub struct CacheSettings {
    pub ttl: Option<Ttl>,
    /// `None` leaves Varnish's default_grace; `Some(0)` disables grace.
    pub grace: Option<u32>,
    /// `None` leaves Varnish's default_keep; `Some(0)` disables keep.
    pub keep: Option<u32>,
}

/// What a policy decides for one response.
#[derive(Debug, Clone, Copy, PartialEq)]
pub enum Decision {
    Cache(CacheSettings),
    Uncacheable,
}

/// One `cacheRuleOverrides` entry, with the policy's settings already filled in
/// for the fields it leaves unset.
#[derive(Debug)]
struct CompiledOverride {
    status: Vec<StatusRange>,
    response_headers: Vec<HeaderMatchCompiled>,
    decision: Decision,
}

impl CompiledOverride {
    fn compile(o: &CacheOverride, base: &CacheSettings) -> Result<Self, String> {
        // The operator rejects these too. Without a condition the override would
        // match every response, and with `uncacheable` the settings would be
        // silently ignored.
        if o.status.is_empty() && o.response_headers.is_empty() {
            return Err("no status or response_headers to match".to_string());
        }
        let has_settings = o.default_ttl_seconds.is_some()
            || o.forced_ttl_seconds.is_some()
            || o.grace_seconds.is_some()
            || o.keep_seconds.is_some();
        if o.uncacheable && has_settings {
            return Err("uncacheable cannot be combined with TTL, grace or keep".to_string());
        }
        let decision = if o.uncacheable {
            Decision::Uncacheable
        } else {
            Decision::Cache(CacheSettings {
                ttl: Ttl::from_config(o.default_ttl_seconds, o.forced_ttl_seconds).or(base.ttl),
                grace: o.grace_seconds.or(base.grace),
                keep: o.keep_seconds.or(base.keep),
            })
        };
        Ok(Self {
            status: o.status.clone(),
            response_headers: o
                .response_headers
                .iter()
                .map(HeaderMatchCompiled::from_config)
                .collect::<Result<_, _>>()?,
            decision,
        })
    }

    fn matches(&self, status: u16, header: impl Fn(&HeaderMatchCompiled) -> bool) -> bool {
        (self.status.is_empty()
            || self
                .status
                .iter()
                .any(|r| (r.min..=r.max).contains(&status)))
            && self.response_headers.iter().all(header)
    }
}

/// A cache policy with its regexes compiled.
#[derive(Debug)]
pub struct CompiledCachePolicy {
    /// `namespace/name` of the VarnishCachePolicy.
    pub name: String,
    /// Settings for responses no override matches.
    base: CacheSettings,
    overrides: Vec<CompiledOverride>,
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
        let base = CacheSettings {
            ttl: Ttl::from_config(cp.default_ttl_seconds, cp.forced_ttl_seconds),
            grace: cp.grace_seconds,
            keep: cp.keep_seconds,
        };
        let overrides = cp
            .overrides
            .iter()
            .enumerate()
            .map(|(i, o)| {
                CompiledOverride::compile(o, &base).map_err(|e| format!("override {}: {}", i, e))
            })
            .collect::<Result<_, _>>()?;
        Ok(Self {
            name: name.to_string(),
            base,
            overrides,
            cache_key: cp.cache_key.clone(),
            bypass_headers,
        })
    }

    /// Decide what to do with a response: the first matching override, or the
    /// policy's own settings. `header` tells whether the response matches a
    /// header condition.
    pub fn decide(&self, status: u16, header: impl Fn(&HeaderMatchCompiled) -> bool) -> Decision {
        self.overrides
            .iter()
            .find(|o| o.matches(status, &header))
            .map_or(Decision::Cache(self.base), |o| o.decision)
    }
}

/// Compile every policy on its own.
///
/// A policy that does not compile is left out of the map and reported: routes
/// naming it keep routing but are passed. Bypass rules and overrides can exist
/// to keep things (e.g. authenticated requests) out of the cache, so when one
/// can't be evaluated, caching nothing is the safe choice.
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

    #[test]
    fn test_malformed_override_drops_policy() {
        let status = serde_json::json!([{"min": 404, "max": 404}]);
        let mut bad = vec![
            serde_json::json!({"uncacheable": true}),
            serde_json::json!({"status": [], "response_headers": [], "forced_ttl_seconds": 5}),
        ];
        for field in [
            "default_ttl_seconds",
            "forced_ttl_seconds",
            "grace_seconds",
            "keep_seconds",
        ] {
            // An explicit zero is a setting too.
            bad.push(serde_json::json!({"status": status, "uncacheable": true, field: 0}));
        }
        for o in bad {
            let (compiled, problems) = compile_cache_policies(&policies(serde_json::json!({
                "default/bad": {"default_ttl_seconds": 60, "overrides": [o]},
                "default/good": {
                    "default_ttl_seconds": 60,
                    "overrides": [{"status": status, "uncacheable": true}]
                }
            })));
            assert!(!compiled.contains_key("default/bad"), "accepted {}", o);
            assert!(compiled.contains_key("default/good"));
            assert_eq!(problems.len(), 1);
            assert!(problems[0].contains("default/bad: override 0"));
        }
    }

    fn compile(json: serde_json::Value) -> CompiledCachePolicy {
        CompiledCachePolicy::compile("default/p", &serde_json::from_value(json).unwrap()).unwrap()
    }

    fn cache(ttl: Ttl, grace: Option<u32>, keep: Option<u32>) -> Decision {
        Decision::Cache(CacheSettings {
            ttl: Some(ttl),
            grace,
            keep,
        })
    }

    #[test]
    fn test_first_matching_override_wins() {
        let p = compile(serde_json::json!({
            "default_ttl_seconds": 300,
            "grace_seconds": 30,
            "overrides": [
                {"status": [{"min": 404, "max": 404}], "forced_ttl_seconds": 1},
                {"status": [{"min": 400, "max": 499}, {"min": 503, "max": 503}], "uncacheable": true}
            ]
        }));
        let decide = |status| p.decide(status, |_| false);
        assert_eq!(decide(200), cache(Ttl::Default(300), Some(30), None));
        assert_eq!(decide(404), cache(Ttl::Forced(1), Some(30), None));
        assert_eq!(decide(400), Decision::Uncacheable);
        assert_eq!(decide(499), Decision::Uncacheable);
        assert_eq!(decide(503), Decision::Uncacheable);
        assert_eq!(decide(500), cache(Ttl::Default(300), Some(30), None));
    }

    #[test]
    fn test_unset_override_fields_fall_back() {
        let p = compile(serde_json::json!({
            "forced_ttl_seconds": 300,
            "grace_seconds": 30,
            "keep_seconds": 60,
            "overrides": [
                {"status": [{"min": 200, "max": 200}], "grace_seconds": 0},
                {"status": [{"min": 404, "max": 404}], "default_ttl_seconds": 5, "keep_seconds": 0}
            ]
        }));
        assert_eq!(
            p.decide(200, |_| false),
            cache(Ttl::Forced(300), Some(0), Some(60))
        );
        // The rule's defaultTTL replaces the policy's forcedTTL.
        assert_eq!(
            p.decide(404, |_| false),
            cache(Ttl::Default(5), Some(30), Some(0))
        );
    }

    #[test]
    fn test_status_and_headers_must_both_match() {
        let p = compile(serde_json::json!({
            "default_ttl_seconds": 300,
            "overrides": [{
                "status": [{"min": 200, "max": 299}],
                "response_headers": [{"name": "X-Live", "value": "1", "type": "Exact"}],
                "uncacheable": true
            }]
        }));
        assert_eq!(p.decide(200, |_| true), Decision::Uncacheable);
        assert_ne!(p.decide(200, |_| false), Decision::Uncacheable);
        assert_ne!(p.decide(404, |_| true), Decision::Uncacheable);
    }
}
