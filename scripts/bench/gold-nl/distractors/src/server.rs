use crate::config;

/// Bring the service up.
pub fn start_server(path: &str) -> String {
    let cfg = config::load_config(path);
    format!("listening on {}", cfg.listen)
}
