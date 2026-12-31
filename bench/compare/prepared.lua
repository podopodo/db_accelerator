-- sysbench script: every event prepares one read, runs it and closes it, as
-- PHP does for each query with parameters when PDO does not emulate them.
sysbench.cmdline.options = {
  table_size = { "Rows in sbtest1", 50000 },
}

local connection

-- tags: benchmark_latency
function thread_init()
  connection = sysbench.sql.driver():connect()
end

-- tags: benchmark_latency
function event()
  local statement = connection:prepare("SELECT c FROM sbtest1 WHERE id = ?")
  local id = statement:bind_create(sysbench.sql.type.INT)
  statement:bind_param(id)
  id:set(sysbench.rand.uniform(1, sysbench.opt.table_size))
  statement:execute():free()
  statement:close()
end
