-- sysbench script: every event is one web request as PHP makes it. It connects,
-- sends its settings, reads, writes in a transaction, does other work while the
-- connection stays open, and leaves. Failed requests are counted, not fatal.
ffi.cdef("int usleep(unsigned int microseconds);")

sysbench.cmdline.options = {
  table_size = { "Rows in sbtest1", 50000 },
  reads = { "Reads for each request", 10 },
  other_work = { "Milliseconds of other work while connected", 100 },
}

local driver, failed, first = nil, 0, nil

-- tags: benchmark_requests
function thread_init()
  driver = sysbench.sql.driver()
end

-- tags: benchmark_requests
local function visit(connection)
  local size, reads, pause = sysbench.opt.table_size, sysbench.opt.reads, sysbench.opt.other_work * 1000 / sysbench.opt.reads
  connection:query("SET NAMES utf8mb4")
  for _ = 1, reads do
    connection:query("SELECT c FROM sbtest1 WHERE id = " .. sysbench.rand.uniform(1, size))
    ffi.C.usleep(pause)
  end
  connection:query("BEGIN")
  connection:query("UPDATE sbtest1 SET k = k + 1 WHERE id = " .. sysbench.rand.uniform(1, size))
  connection:query("COMMIT")
end

-- tags: benchmark_requests
local function request()
  local connection = driver:connect()
  local ok, why = pcall(visit, connection)
  connection:disconnect()
  if not ok then error(why, 0) end
end

-- tags: benchmark_requests
function event()
  local ok, why = pcall(request)
  if not ok then
    failed = failed + 1
    first = first or tostring(why.sql_errmsg or why)
  end
end

-- tags: benchmark_requests
function thread_done()
  if failed > 0 then print("FAILED " .. failed .. " " .. first) end
end
