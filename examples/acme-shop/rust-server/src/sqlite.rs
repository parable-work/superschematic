//! shop-orders' implementations over a SQLite file of shop-db's tables, with
//! the `sqlite` feature. shop-db lists `sqlite` in `outputs.sql.dialects`, so
//! its build writes the tables' SQLite DDL, `sql/shop-db/sqlite/create.sql`,
//! and `superschematic migrate plan --dialect sqlite` plans the file that
//! `superschematic-migrate apply` migrates. The generated repositories
//! apply the filters, search, sorting and page boundaries. SQLite-specific
//! statements handle setup and seeding, the price snapshot and aggregate
//! in place_order, and reading lines in their insertion order.
//!
//! One connection serves every request, behind a mutex, and a statement
//! blocks the executor while it runs, as the version graph's rusqlite
//! binding does (D32): one process writes the file, and every statement
//! here is short.

use std::collections::BTreeMap;
use std::fmt;
use std::sync::{Mutex, MutexGuard};

use acme_shop_db_types::orm::{
    sqlite::Repositories, OrderCreate, OrderFilter, OrderRow, OrderUpdate, ProductFilter,
    ProductRow, ReviewCreate, ReviewFilter, ReviewRow,
};
use acme_shop_orders_api::{
    types, OrderCancelOrderArgs, OrderGetOrderArgs, OrderImplementation, OrderListOrdersArgs,
    OrderPlaceOrderArgs, ProductCatalogGetProductArgs, ProductCatalogImplementation,
    ProductCatalogListProductsArgs, ProductReviewsImplementation, ProductReviewsListReviewsArgs,
    ProductReviewsWriteReviewArgs,
};
use async_trait::async_trait;
use rusqlite::{params, Connection, OpenFlags, OptionalExtension};
use superschematic_http_runtime::orm::{
    self, ConstraintKind, Equals, FindOptions, Ordered, PageOptions, RowPage, WriteOptions,
};
use superschematic_http_runtime::page::{refused_cursor, Cursor, Page, PageRequest, Sort};
use superschematic_http_runtime::{ApiError, RequestContext};

use crate::{caller, order_order, product_order, review_order, sees_every_order, sort_field};

/// The shop's catalog, orders and reviews in a SQLite file.
pub struct SqliteShop {
    conn: Mutex<Connection>,
}

/// Why `SqliteShop::open` refused a database URL: it names another kind of
/// database, SQLite could not open or read it, or it holds none of
/// shop-db's tables.
#[derive(Debug)]
pub struct OpenError(Refusal);

/// A refusal names a SQLite database by its URL, a path or a `file:` URI.
/// It names another kind of database by its scheme alone: that URL may
/// hold a server's password, so neither the message nor `Debug` shows it.
#[derive(Debug)]
enum Refusal {
    NotSqlite {
        scheme: String,
    },
    Unreadable {
        database: String,
        cause: rusqlite::Error,
    },
    NotMigrated {
        database: String,
    },
}

impl fmt::Display for OpenError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match &self.0 {
            Refusal::NotSqlite { scheme } => write!(
                f,
                "a {scheme}:// URL is not a SQLite database: give a sqlite: URL, a file: URI or a path"
            ),
            Refusal::Unreadable { database, cause } => write!(f, "open {database}: {cause}"),
            Refusal::NotMigrated { database } => write!(
                f,
                "{database} holds no shop-db tables: apply shop-db's SQLite plan to it with superschematic-migrate"
            ),
        }
    }
}

impl std::error::Error for OpenError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match &self.0 {
            Refusal::Unreadable { cause, .. } => Some(cause),
            _ => None,
        }
    }
}

/// shop-db's tables the shop reads and writes.
const TABLES: [&str; 5] = ["user", "product", "order", "order_line", "review"];

impl SqliteShop {
    /// Opens the database `url` names, as superschematic-migrate reads its
    /// `--database-url`: `sqlite:PATH` and `sqlite://PATH` are PATH, and so
    /// is a bare path; a `file:` URI opens as a URI. The file must exist and
    /// hold shop-db's tables. A URL with any other scheme, such as a
    /// `postgres://` one, is refused, its scheme alone in the error.
    pub fn open(url: &str) -> Result<Self, OpenError> {
        let path = database_path(url).map_err(|scheme| {
            OpenError(Refusal::NotSqlite {
                scheme: scheme.to_owned(),
            })
        })?;
        let unreadable = |cause| {
            OpenError(Refusal::Unreadable {
                database: url.to_owned(),
                cause,
            })
        };
        let flags = OpenFlags::SQLITE_OPEN_READ_WRITE
            | OpenFlags::SQLITE_OPEN_URI
            | OpenFlags::SQLITE_OPEN_NO_MUTEX;
        let conn = Connection::open_with_flags(path, flags).map_err(unreadable)?;
        match Self::with_connection(conn) {
            Ok(Some(shop)) => Ok(shop),
            Ok(None) => Err(OpenError(Refusal::NotMigrated {
                database: url.to_owned(),
            })),
            Err(err) => Err(unreadable(err)),
        }
    }

    /// The shop over `conn`, or `None` when it holds none of shop-db's
    /// tables.
    pub fn with_connection(conn: Connection) -> rusqlite::Result<Option<Self>> {
        // SQLite enforces the foreign keys shop-db declares only on a
        // connection that turns them on.
        conn.pragma_update(None, "foreign_keys", true)?;
        let mut stmt =
            conn.prepare("SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = ?1")?;
        for table in TABLES {
            let found: i64 = stmt.query_row([table], |row| row.get(0))?;
            if found == 0 {
                return Ok(None);
            }
        }
        drop(stmt);
        Ok(Some(Self {
            conn: Mutex::new(conn),
        }))
    }

    /// Adds a user, unless one has the id or the email: a review's author
    /// and an order's customer must be one.
    pub fn add_user(
        &self,
        id: &types::IdentityUUID,
        email: &str,
        name: &str,
    ) -> rusqlite::Result<()> {
        self.conn().execute(
            r#"INSERT INTO "user" (id, email, name) VALUES (?1, ?2, ?3) ON CONFLICT DO NOTHING"#,
            params![uuid_text(id), email, name],
        )?;
        Ok(())
    }

    /// Adds a product to the catalog at its price in cents, in stock, unless
    /// one has the id or the SKU.
    pub fn add_product(
        &self,
        id: &types::IdentityUUID,
        sku: &str,
        name: &str,
        price_cents: i64,
    ) -> rusqlite::Result<()> {
        self.conn().execute(
            "INSERT INTO product (id, sku, name, price_cents, in_stock) VALUES (?1, ?2, ?3, ?4, 1) ON CONFLICT DO NOTHING",
            params![uuid_text(id), sku, name, price_cents],
        )?;
        Ok(())
    }

    fn conn(&self) -> MutexGuard<'_, Connection> {
        self.conn
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner())
    }
}

/// The path, or `file:` URI, a database URL names, or else the scheme of
/// a URL that names another kind of database (`postgres` of
/// `postgres://...`). A string without a scheme is a path.
pub(crate) fn database_path(url: &str) -> Result<&str, &str> {
    let has_scheme = |scheme: &str| {
        url.get(..scheme.len())
            .is_some_and(|prefix| prefix.eq_ignore_ascii_case(scheme))
    };
    if has_scheme("sqlite:") {
        let path = &url["sqlite:".len()..];
        return Ok(path.strip_prefix("//").unwrap_or(path));
    }
    if has_scheme("file:") {
        return Ok(url);
    }
    match url.split_once("://") {
        Some((scheme, _)) if is_scheme(scheme) => Err(scheme),
        _ => Ok(url),
    }
}

/// Whether `name` is a URL scheme (RFC 3986): a letter, then letters,
/// digits, `+`, `-` and `.`.
fn is_scheme(name: &str) -> bool {
    let mut chars = name.chars();
    chars
        .next()
        .is_some_and(|first| first.is_ascii_alphabetic())
        && chars.all(|c| c.is_ascii_alphanumeric() || matches!(c, '+' | '-' | '.'))
}

/// A UUID as shop-db's SQLite tables hold it: hyphenated text.
fn uuid_text(id: &types::IdentityUUID) -> String {
    id.as_uuid().to_string()
}

/// The caller's user id.
fn shopper(ctx: &RequestContext) -> Result<types::IdentityUUID, ApiError> {
    caller(ctx)
        .parse::<types::IdentityUUID>()
        .map_err(|_| ApiError::forbidden("the caller is not a user of the shop"))
}

/// The customer whose orders the caller reads and cancels: the caller, by
/// their id as the tables hold it, or, for staff, every customer (`None`).
fn customer_of(ctx: &RequestContext) -> Result<Option<types::IdentityUUID>, ApiError> {
    if sees_every_order(ctx) {
        Ok(None)
    } else {
        shopper(ctx).map(Some)
    }
}

fn internal(err: impl fmt::Display) -> ApiError {
    ApiError::internal(err.to_string())
}

fn write_error(err: orm::Error) -> ApiError {
    match err {
        orm::Error::Constraint(c) if c.kind == ConstraintKind::ForeignKey => {
            ApiError::forbidden("the caller is not a user of the shop")
        }
        err => internal(err),
    }
}

/// Keep the SQLite server's cursor format: a lowercase hyphenated UUID.
/// The repositories accept this spelling and return UUIDs in base62.
fn page_options(page: &PageRequest, default: &str) -> Result<PageOptions, ApiError> {
    let after = if let Some(cursor) = &page.cursor {
        let key = cursor.decode::<String>()?;
        let id = key.parse().map_err(|_| refused_cursor())?;
        if key != uuid_text(&id) {
            return Err(refused_cursor());
        }
        Some(key.into())
    } else {
        None
    };
    Ok(PageOptions {
        sort: Some(sort_field(page.sort.as_ref(), default).into()),
        desc: page.sort.as_ref().is_some_and(Sort::desc),
        after,
        limit: Some(u32::try_from(page.limit.max(1)).unwrap_or(u32::MAX)),
        ..Default::default()
    })
}

fn page<T>(
    rows: Result<RowPage<T>, orm::Error>,
    id: impl Fn(&T) -> types::IdentityUUID,
) -> Result<Page<T>, ApiError> {
    let rows = rows.map_err(|err| match err {
        orm::Error::PageKey(_) => refused_cursor(),
        err => internal(err),
    })?;
    let next = rows
        .next
        .and_then(|_| rows.rows.last())
        .map(|row| Cursor::encode(&uuid_text(&id(row))))
        .transpose()?;
    Ok(Page {
        items: rows.rows,
        next,
    })
}

fn order_view(row: OrderRow) -> types::OrderView {
    types::OrderView {
        id: row.id,
        status: row.status,
        placed_at: row.placed_at,
        shipping_address: row.shipping_address,
        cancel_reason: row.cancel_reason,
        total_cents: row.total_cents,
        lines: Vec::new(),
    }
}

/// `rowid` records the order in which the lines were placed. It is not a
/// field in the generated repository. Read a page's lines in one query.
fn load_lines(conn: &Connection, orders: &mut [types::OrderView]) -> Result<(), ApiError> {
    if orders.is_empty() {
        return Ok(());
    }
    let mut by_id: BTreeMap<_, _> = orders
        .iter_mut()
        .map(|order| (uuid_text(&order.id), order))
        .collect();
    let ids = serde_json::to_string(&by_id.keys().collect::<Vec<_>>()).map_err(internal)?;
    let mut stmt = conn
        .prepare_cached(
            "SELECT order_id, id, quantity, unit_price_cents, product_id FROM order_line
             WHERE order_id IN (SELECT value FROM json_each(?1)) ORDER BY rowid",
        )
        .map_err(internal)?;
    let mut lines = stmt.query([ids]).map_err(internal)?;
    while let Some(line) = lines.next().map_err(internal)? {
        let key: String = line.get(0).map_err(internal)?;
        let order = by_id
            .get_mut(&key)
            .ok_or_else(|| internal("unexpected order id"))?;
        order.lines.push(types::OrderLineView {
            id: line
                .get::<_, String>(1)
                .map_err(internal)?
                .parse()
                .map_err(internal)?,
            quantity: line.get(2).map_err(internal)?,
            unit_price_cents: line.get(3).map_err(internal)?,
            product_id: line
                .get::<_, String>(4)
                .map_err(internal)?
                .parse()
                .map_err(internal)?,
        });
    }
    Ok(())
}

/// Another customer's order is the 404 of one no one placed.
fn read_order(
    repositories: &Repositories<'_>,
    id: types::IdentityUUID,
    customer: Option<types::IdentityUUID>,
) -> Result<OrderRow, ApiError> {
    repositories
        .order()
        .map_err(internal)?
        .find_one(
            Some(&OrderFilter {
                id: Some(Equals::eq(id)),
                customer_id: customer.map(Equals::eq),
                ..Default::default()
            }),
            &FindOptions::default(),
        )
        .map_err(internal)?
        .ok_or_else(|| ApiError::not_found("order not found"))
}

fn with_lines(conn: &Connection, row: OrderRow) -> Result<types::OrderView, ApiError> {
    let mut order = order_view(row);
    load_lines(conn, std::slice::from_mut(&mut order))?;
    Ok(order)
}

#[async_trait]
impl OrderImplementation for SqliteShop {
    /// The caller's orders, or every customer's for staff, in the page's
    /// sort, by when each was placed or by its total, of the statuses the
    /// request's filter keeps (D106), or of every status when it filters
    /// by none. A cursor names the order a page ends at, and the caller's
    /// condition holds every page beside the filter's, so a shopper's
    /// pages hold their own orders alone.
    async fn list_orders(
        &self,
        ctx: RequestContext,
        args: OrderListOrdersArgs,
    ) -> Result<Page<types::OrderView>, ApiError> {
        order_order(args.page.sort.as_ref())?;
        let filter = OrderFilter {
            customer_id: customer_of(&ctx)?.map(Equals::eq),
            status: args.filter.status.map(Into::into),
            ..Default::default()
        };
        let options = page_options(&args.page, "placedAt")?;
        let conn = self.conn();
        let repositories = Repositories::new(&conn).map_err(internal)?;
        let rows = repositories
            .order()
            .map_err(internal)?
            .find_page(Some(&filter), &options);
        let mut orders = page(rows, |row| row.id)?.map(order_view);
        load_lines(&conn, &mut orders.items)?;
        Ok(orders)
    }

    async fn place_order(
        &self,
        ctx: RequestContext,
        args: OrderPlaceOrderArgs,
    ) -> Result<types::OrderView, ApiError> {
        let customer = shopper(&ctx)?;
        let mut conn = self.conn();
        let tx = conn.transaction().map_err(internal)?;
        let repositories = Repositories::new(&tx).map_err(internal)?;
        let order = repositories
            .order()
            .map_err(internal)?
            .create_one(&OrderCreate {
                id: None,
                customer_id: customer,
                status: Some(types::OrderStatus::Placed),
                shipping_address: args.input.shipping_address,
                placed_at: None,
                cancel_reason: None,
                checkout_id: None,
                total_cents: 0,
            })
            .map_err(write_error)?;
        // INSERT ... SELECT snapshots the current price without a second
        // query. The aggregate reads the prices actually written.
        let id = uuid_text(&order.id);
        for line in &args.input.lines {
            // Each line takes the product's price as it is now.
            let added = tx
                .query_row(
                    "INSERT INTO order_line (order_id, product_id, quantity, unit_price_cents)
                    SELECT ?1, id, ?2, price_cents FROM product WHERE id = ?3 RETURNING id",
                    params![id, line.quantity as i64, uuid_text(&line.product_id)],
                    |_| Ok(()),
                )
                .optional()
                .map_err(internal)?;
            if added.is_none() {
                return Err(ApiError::bad_request(format!(
                    "no product has id {}",
                    line.product_id
                )));
            }
        }
        tx.execute(
            r#"UPDATE "order" SET total_cents = (SELECT sum(quantity * unit_price_cents) FROM order_line WHERE order_id = ?1) WHERE id = ?1"#,
            [&id],
        )
        .map_err(internal)?;
        let order = with_lines(&tx, read_order(&repositories, order.id, Some(customer))?)?;
        tx.commit().map_err(internal)?;
        Ok(order)
    }

    /// The caller's order, or any for staff.
    async fn get_order(
        &self,
        ctx: RequestContext,
        args: OrderGetOrderArgs,
    ) -> Result<types::OrderView, ApiError> {
        let customer = customer_of(&ctx)?;
        let conn = self.conn();
        let repositories = Repositories::new(&conn).map_err(internal)?;
        with_lines(&conn, read_order(&repositories, args.id, customer)?)
    }

    /// Cancels the caller's order, or any for staff, while it is placed.
    async fn cancel_order(
        &self,
        ctx: RequestContext,
        args: OrderCancelOrderArgs,
    ) -> Result<types::OrderView, ApiError> {
        let customer = customer_of(&ctx)?;
        let mut conn = self.conn();
        let tx = conn.transaction().map_err(internal)?;
        let repositories = Repositories::new(&tx).map_err(internal)?;
        let order = read_order(&repositories, args.id, customer)?;
        if order.status != types::OrderStatus::Placed {
            return Err(ApiError::conflict(format!(
                "order {} is {}",
                args.id,
                order.status.as_str()
            )));
        }
        let updated = repositories
            .order()
            .map_err(internal)?
            .update_one(
                &args.id,
                &OrderUpdate {
                    status: Some(types::OrderStatus::Cancelled),
                    cancel_reason: Some(args.reason),
                    ..Default::default()
                },
                &WriteOptions::default(),
            )
            .map_err(internal)?;
        let order = with_lines(&tx, updated)?;
        tx.commit().map_err(internal)?;
        Ok(order)
    }
}

fn product_view(row: ProductRow) -> types::ProductView {
    types::ProductView {
        id: row.id,
        sku: row.sku,
        name: row.name,
        price_cents: row.price_cents,
        in_stock: row.in_stock,
    }
}

fn product(
    repositories: &Repositories<'_>,
    id: &types::IdentityUUID,
) -> Result<ProductRow, ApiError> {
    repositories
        .product()
        .map_err(internal)?
        .get_one(id)
        .map_err(|err| match err {
            orm::Error::NotFound(_) => ApiError::not_found("product not found"),
            err => internal(err),
        })
}

#[async_trait]
impl ProductCatalogImplementation for SqliteShop {
    /// The products in the page's sort, by name or by price: those with
    /// the given ids when there are any, the lookup a page that holds
    /// products' ids names them through (D61), and those whose
    /// `search_text`, the name shop-db's `@searchField` holds, holds each
    /// word of `q`, the search a product picker finds them by (D61,
    /// amended).
    async fn list_products(
        &self,
        _ctx: RequestContext,
        args: ProductCatalogListProductsArgs,
    ) -> Result<Page<types::ProductView>, ApiError> {
        product_order(args.page.sort.as_ref())?;
        let options = page_options(&args.page, "name")?;
        let filter = ProductFilter {
            id: args.ids.filter(|ids| !ids.is_empty()).map(|ids| Equals {
                in_: ids,
                ..Default::default()
            }),
            search_text: args.q,
            ..Default::default()
        };
        let conn = self.conn();
        let repositories = Repositories::new(&conn).map_err(internal)?;
        let rows = repositories
            .product()
            .map_err(internal)?
            .find_page(Some(&filter), &options);
        Ok(page(rows, |row| row.id)?.map(product_view))
    }

    async fn get_product(
        &self,
        _ctx: RequestContext,
        args: ProductCatalogGetProductArgs,
    ) -> Result<types::ProductView, ApiError> {
        let conn = self.conn();
        let repositories = Repositories::new(&conn).map_err(internal)?;
        product(&repositories, &args.product_id).map(product_view)
    }
}

fn review_view(row: ReviewRow) -> types::ReviewView {
    types::ReviewView {
        id: row.id,
        rating: row.rating,
        title: row.title,
        body: row.body,
        created_at: row.created_at,
    }
}

#[async_trait]
impl ProductReviewsImplementation for SqliteShop {
    /// A product's reviews in the page's sort, by when each was written or
    /// by its rating, those rated `min_rating` or more when it is given. A
    /// search, `q`, keeps the reviews whose `search_text`, the title and
    /// body shop-db's `@searchField`s join, holds each of its words:
    /// SQLite's `LIKE` folds ASCII letters alone, and reads every review of
    /// the product, as D62 says.
    async fn list_reviews(
        &self,
        _ctx: RequestContext,
        args: ProductReviewsListReviewsArgs,
    ) -> Result<Page<types::ReviewView>, ApiError> {
        review_order(args.page.sort.as_ref())?;
        let options = page_options(&args.page, "createdAt")?;
        let filter = ReviewFilter {
            product_id: Some(Equals::eq(args.product_id)),
            rating: args.min_rating.map(|min| Ordered {
                gte: Some(min),
                ..Default::default()
            }),
            search_text: args.q,
            ..Default::default()
        };
        let conn = self.conn();
        let repositories = Repositories::new(&conn).map_err(internal)?;
        let rows = repositories
            .review()
            .map_err(internal)?
            .find_page(Some(&filter), &options);
        Ok(page(rows, |row| row.id)?.map(review_view))
    }

    async fn write_review(
        &self,
        ctx: RequestContext,
        args: ProductReviewsWriteReviewArgs,
    ) -> Result<types::ReviewView, ApiError> {
        let author = shopper(&ctx)?;
        let conn = self.conn();
        let repositories = Repositories::new(&conn).map_err(internal)?;
        product(&repositories, &args.product_id)?;
        repositories
            .review()
            .map_err(internal)?
            .create_one(&ReviewCreate {
                id: None,
                product_id: args.product_id,
                author_id: author,
                rating: args.input.rating,
                title: args.input.title,
                body: args.input.body,
            })
            .map(review_view)
            .map_err(|err| match err {
                orm::Error::Constraint(c) if c.kind == ConstraintKind::Unique => {
                    ApiError::conflict("you have already reviewed this product")
                }
                err => write_error(err),
            })
    }
}
