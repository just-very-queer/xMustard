/// A fixed set of reusable database connections.
pub struct ConnectionPool {
    idle: Vec<u32>,
}

impl ConnectionPool {
    /// Hand out an idle connection, if any.
    pub fn checkout(&mut self) -> Option<u32> {
        self.idle.pop()
    }

    /// Give a connection back to the pool.
    pub fn give_back(&mut self, conn: u32) {
        self.idle.push(conn);
    }
}
