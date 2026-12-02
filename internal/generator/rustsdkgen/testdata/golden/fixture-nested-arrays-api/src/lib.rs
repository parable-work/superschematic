#![allow(clippy::module_name_repetitions)]

pub use schemas_fixture_nested_arrays_api_types as types;

pub mod client;
pub mod errors;
pub mod namespaces;
pub mod runtime;
pub mod sdk;

pub use client::{
    ClientConfig, ClientIdentity, RefreshTokenCallback, RefreshTokenFuture, ServiceCredential, ServiceTokenFuture,
    ServiceTokenSource, TokenProvider, TokenProviderFuture,
};
pub use errors::{ApiProblem, ClientTooOld, SDKError};
pub use runtime::{
    ForwardedUser, MultipartBody, RequestHook, RequestOptions, UploadFile,
};
pub use sdk::FixtureNestedArraysApiSdk;
