package rustsdkgen

// clientSizeSDKTest is tests/client_size.rs of the fixture-nested-arrays-api
// SDK crate, which TestNestedArraysSDKCrateBuildsAndRuns builds, with
// SDK_CRATE replaced by the crate's module name. The client is one Arc of
// its state, a pointer's size, so the SDK and each namespace hold a pointer
// rather than a copy of the client's state, and a future that holds the SDK
// stays small (an SDK of 34 namespaces copied into each async frame of a
// debug build overflowed a 2 MiB thread stack); a clone and an SDK made with
// a with_ method share or copy only that pointer.
const clientSizeSDKTest = `use SDK_CRATE::client::{ClientConfig, HttpClient};
use SDK_CRATE::FixtureNestedArraysApiSdk;

#[test]
fn the_client_is_one_pointer() {
    assert_eq!(size_of::<HttpClient>(), size_of::<usize>());
}

#[test]
fn the_sdk_holds_a_pointer_per_namespace() {
    // The client and the grid namespace, a client each.
    assert!(
        size_of::<FixtureNestedArraysApiSdk>() <= 2 * size_of::<usize>(),
        "the SDK is {} bytes",
        size_of::<FixtureNestedArraysApiSdk>()
    );
}

#[test]
fn with_methods_keep_the_client_working() {
    let sdk = FixtureNestedArraysApiSdk::new(ClientConfig::with_base_url("http://localhost:1", None, None)).unwrap();
    let retrying = sdk.clone().with_max_rate_limit_retries(0);
    assert_eq!(size_of_val(retrying.client()), size_of::<usize>());
    assert_eq!(sdk.client().pool_idle_timeout(), retrying.client().pool_idle_timeout());
}
`
