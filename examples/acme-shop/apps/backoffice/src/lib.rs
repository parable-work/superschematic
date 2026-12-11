//! The program of app Backoffice of shop-stock (D78): the back office
//! staff run the warehouse from, a Topcoat app over shop-stock's Topcoat
//! crate, which a stack runs as a deployable of its own beside shop-stock's
//! server. Its entrypoint, which shop-stack's build writes, builds the
//! parts as the server builds its own: shop-stock's implementations over
//! shop-db's Postgres, where the stack's checkouts hold and take the stock
//! through Inventory's Stock, and its identity service, whose sessions
//! shop-api's sign-in starts. Then it calls `serve`.
//!
//! The pages are under `/stock`: the stock's list and each product's, and
//! the forms that count and receive it; and sign-in, the account, users
//! and roles. Each page calls shop-stock in-process as its caller: staff
//! who hold `stock.write` count and receive stock. The app serves its
//! pages alone: shop-stock's JSON API is not on its address, so exposing
//! the app exposes no more of shop-stock than the pages do.
//! `shop_stock_with_parts_and_api` would mount it at `/api`.
//!
//! The image carries the Topcoat asset bundle, the runtime's script among
//! its files, at `/assets`, beside the binary, where `serve` loads it
//! (`AssetBundle::load()`) and serves Topcoat's runtime. A live list
//! (`pages_live`), one with a filter or a page, then renders a filter's or
//! a page's results in place. shop-stock's stock list has both, since
//! `listStock` pages and filters by `low` (#1201), so with the runtime its
//! filter, its page links and its page size render the list again in
//! place. `stack dev` bundles it beside the binary it runs when the
//! Topcoat CLI is on PATH. Without a bundle there, as when it is not,
//! `serve` says so and serves the pages without the runtime: a live list
//! is a GET form that loads the page.

use acme_shop_stock_api::apps::BackofficeParts;
use acme_shop_stock_topcoat::RouterBuilderShopStockExt;
use topcoat::asset::{AssetBundle, AssetConfig, RouterBuilderAssetExt};
use topcoat::context::{Cx, try_context};
use topcoat::router::{Router, RouterBuilderDiscoverExt, Slot, layout};
use topcoat::runtime::{RuntimeLayer, RuntimeSetup};
use topcoat::view::{View, view};

/// Serves the back office on `parts.addr`, every interface at the port
/// $PORT names, until the process receives Ctrl+C or SIGTERM. It binds the
/// address itself: `topcoat::start` would bind `HOST`, 127.0.0.1 unless
/// set, which no other host reaches. With the asset bundle beside the
/// binary, the router serves Topcoat's runtime: the bundle, and the
/// runtime's layer after `shop_stock_with_parts`, which registers the
/// pages' controls, so a list the runtime renders again meets them as the
/// GET it becomes.
pub async fn serve(parts: BackofficeParts) -> std::io::Result<()> {
    let assets = match AssetBundle::load() {
        Ok(bundle) => Some(AssetConfig::from(bundle)),
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
            println!(
                "no asset bundle beside the binary: a live list loads the page for each filter"
            );
            None
        }
        Err(err) => return Err(err),
    };
    let listener = tokio::net::TcpListener::bind(parts.addr).await?;
    let builder = Router::builder().discover().shop_stock_with_parts(parts);
    let router = match assets {
        Some(assets) => builder.assets(assets).layer(RuntimeLayer::new()).build(),
        None => builder.build(),
    };
    topcoat::serve(listener, router).await
}

/// The document every page renders in, around the pages' own layout,
/// which renders no `<html>`. Its head has each page's metadata and, when
/// the router set the runtime up (`RuntimeSetup`), the runtime's script,
/// which a live list needs to render again in place.
#[layout("/")]
async fn document(cx: &Cx, slot: Slot<'_>) -> topcoat::Result<impl View> {
    let live = try_context::<RuntimeSetup>(cx).is_some();
    Ok(view! {
        <!DOCTYPE html>
        <html lang="en">
            <head>
                topcoat::metadata::tags()
                if live {
                    topcoat::runtime::script()
                }
            </head>
            <body>(slot)</body>
        </html>
    })
}
