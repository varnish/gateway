//! Ban objects by host and URL pattern.
//!
//! Uses varnishd's ban builder instead of `std.ban()`: Varnish Enterprise's
//! `vmod_std` has no `std.ban()`, and the plain `ban()` action reports no errors.
//! The builder is the same in both cores. It also takes each operand on its own,
//! so a value cannot add conditions to the ban.

use std::ffi::{CStr, CString};

use varnish::ffi::{BAN_Abandon, BAN_AddTest, BAN_Build, BAN_Commit};

/// Ban objects whose `x-cache-host` equals `host` and whose `x-cache-url`
/// matches the regex `url_pattern`.
pub fn ban(host: &str, url_pattern: &str) -> Result<(), String> {
    let host = CString::new(host).map_err(|e| format!("invalid host: {e}"))?;
    let url_pattern = CString::new(url_pattern).map_err(|e| format!("invalid URL pattern: {e}"))?;
    let tests: [(&CStr, &CStr, &CStr); 2] = [
        (c"obj.http.x-cache-host", c"==", &host),
        (c"obj.http.x-cache-url", c"~", &url_pattern),
    ];

    // SAFETY: `ban` comes from BAN_Build() and is used until BAN_Commit()
    // succeeds, which frees it, or BAN_Abandon() does. The strings outlive the
    // calls. An error string can belong to `ban`, so it is copied before the
    // ban is abandoned.
    unsafe {
        let ban = BAN_Build();
        if ban.is_null() {
            return Err("out of memory".to_string());
        }
        for (field, oper, value) in tests {
            let err = BAN_AddTest(ban, field.as_ptr(), oper.as_ptr(), value.as_ptr());
            if !err.is_null() {
                let msg = CStr::from_ptr(err).to_string_lossy().into_owned();
                BAN_Abandon(ban);
                return Err(msg);
            }
        }
        let err = BAN_Commit(ban);
        if !err.is_null() {
            let msg = CStr::from_ptr(err).to_string_lossy().into_owned();
            BAN_Abandon(ban);
            return Err(msg);
        }
    }
    Ok(())
}
