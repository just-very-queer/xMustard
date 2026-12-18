//! xMustard Rust core: systems-safe ownership of scanning, repo maps,
//! verification, diagnostics, and the durable goal runtime.
//!
//! Memory safety is compiler-enforced for the whole crate.
#![forbid(unsafe_code)]

pub mod approvers;
pub mod changetrack;
pub mod childenv;
pub mod companions;
pub mod cursorhook;
pub mod diagnostics;
pub mod dispatch;
pub mod exactscan;
pub mod gitdiff;
pub mod gitindex;
pub mod goalruntime;
pub mod hashcache;
pub mod index;
pub mod indexcache;
pub mod intent;
pub mod linediff;
pub mod lsp;
pub mod lsp_session;
pub mod ownership;
pub mod passcount;
pub mod repomap;
pub mod run_wrapper;
pub mod scanner;
pub mod search;
pub mod secretpath;
pub mod semantic;
pub mod serve;
pub mod symbolgraph;
pub mod syntaxcheck;
pub mod treesitter;
pub mod verification;
pub mod wiki;
