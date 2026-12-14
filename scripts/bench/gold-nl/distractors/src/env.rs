use std::env;

/// Settings read from the process environment.
pub struct Overrides {
    pub listen: Option<String>,
}

/// Override settings with values from APP_* environment variables.
pub fn load_env_overrides() -> Overrides {
    Overrides {
        listen: env::var("APP_LISTEN").ok(),
    }
}
