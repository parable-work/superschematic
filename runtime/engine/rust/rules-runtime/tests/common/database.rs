//! A Postgres database of a test's own, on the server
//! `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL` names.

use postgres::Client;
use superschematic_engine_pg::tls_for;
use superschematic_rules_runtime::Runtime;

/// A connection with the TLS the URL's sslmode asks for.
pub fn connect(url: &str) -> Result<Client, postgres::Error> {
    let (url, tls) = tls_for(url).expect("the TLS");
    Client::connect(&url, tls)
}

/// A database of its own on the test server, dropped with it.
pub struct Database {
    admin: String,
    pub name: String,
    pub url: String,
}

impl Database {
    pub fn new(test: &str) -> Option<Database> {
        let Ok(admin) = std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL") else {
            println!("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run runtime mode on Postgres");
            return None;
        };
        let name = format!("rules_runtime_{test}_{}", std::process::id());
        let mut client = connect(&admin).expect("the test server");
        client
            .batch_execute(&format!("DROP DATABASE IF EXISTS {name} WITH (FORCE)"))
            .expect("an earlier run's database dropped");
        client
            .batch_execute(&format!("CREATE DATABASE {name}"))
            .expect("the test's database");
        let url = with_database(&admin, &name);
        Some(Database { admin, name, url })
    }

    pub fn open(&self) -> impl Fn() -> Runtime + '_ {
        move || Runtime::postgres(&self.url).expect("the database opens")
    }

    pub fn client(&self) -> Client {
        connect(&self.url).expect("the test's database")
    }
}

impl Drop for Database {
    fn drop(&mut self) {
        if let Ok(mut client) = connect(&self.admin) {
            let _ = client.batch_execute(&format!(
                "DROP DATABASE IF EXISTS {} WITH (FORCE)",
                self.name
            ));
        }
    }
}

/// The URL with another database in its path.
pub fn with_database(url: &str, name: &str) -> String {
    let (base, query) = match url.split_once('?') {
        Some((base, query)) => (base, format!("?{query}")),
        None => (url, String::new()),
    };
    let scheme_end = base.find("://").map_or(0, |at| at + 3);
    let path_at = base[scheme_end..]
        .find('/')
        .map_or(base.len(), |at| scheme_end + at);
    format!("{}/{name}{query}", &base[..path_at])
}
