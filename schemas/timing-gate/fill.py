#!/usr/bin/env python3
"""Fills the empty copy of make-copy.sh from the live server. usage: fill.py LIVE_PORT COPY_PORT DATABASE

The live server only gets SHOW and SELECT. The copy is read back and must hold what was read. Settings whose key looks like a secret are left out, and the big event
tables are made but stay empty. DOLT (default: dolt on PATH) is the client, HOME must be the copy's own home.
"""
import json
import os
import re
import subprocess
import sys

EMPTY = {'events', 'wisp_events', '__gc_read_only_probe', 'local_metadata', 'leases', 'bd_events_seq'}
SECRET = re.compile('token|secret|pass|key', re.IGNORECASE)


def sql(port, database, query=None, stdin=None):
    command = [os.environ.get('DOLT', 'dolt'), '--host', '127.0.0.1', '--port', str(port), '--user', 'root', '--password', '',
               '--no-tls', '--use-db', database, 'sql']
    command += ['-r', 'json', '-q', query] if query else []
    done = subprocess.run(command, input=stdin, capture_output=True, text=True)
    if done.returncode:
        sys.exit(f'fill: port {port}: {done.stderr[:400]} {done.stdout[:200]}')
    return json.loads(done.stdout or '{}').get('rows', []) if query else []


def literal(value):
    if value is None:
        return 'NULL'
    if isinstance(value, (dict, list)):
        value = json.dumps(value)
    elif isinstance(value, bool):
        value = int(value)
    return "'" + str(value).replace('\\', '\\\\').replace("'", "''") + "'"


def inserts(table, columns, rows):
    names = ','.join(f'`{c}`' for c in columns)
    for at in range(0, len(rows), 400):
        values = ','.join('(' + ','.join(literal(row.get(c)) for c in columns) + ')' for row in rows[at:at + 400])
        yield f'INSERT INTO `{table}` ({names}) VALUES {values};'


def differs(rows, copied, columns):
    """True when the two lists of rows do not hold the same values in these columns, in any order."""
    def key(some):
        return sorted(json.dumps([row.get(c) for c in columns], sort_keys=True) for row in some)
    return key(rows) != key(copied)


def main():
    live, copy, database = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3]
    if live == copy:
        sys.exit('fill: the copy may not be the live server')
    kinds = {next(v for k, v in row.items() if k != 'Table_type'): row['Table_type'] for row in sql(live, database, 'SHOW FULL TABLES')}
    tables = [name for name, kind in kinds.items() if 'VIEW' not in kind.upper()]
    out = ['SET foreign_key_checks=0;']
    # What is never committed (the wisps) stays so on the copy.
    ignored = sql(live, database, 'SELECT * FROM dolt_ignore')
    out += [f"REPLACE INTO dolt_ignore VALUES ({literal(row['pattern'])}, {'true' if row.get('ignored') else 'false'});" for row in ignored]
    for table in tables:
        out.append(sql(live, database, f'SHOW CREATE TABLE `{table}`')[0]['Create Table'] + ';')
    filled = {}
    for table in tables:
        if table in EMPTY:
            continue
        rows = sql(live, database, f'SELECT * FROM `{table}`')
        if table == 'config':
            rows = [row for row in rows if not SECRET.search(str(row.get('key', '')))]
        # Leave out computed columns only: Dolt marks an ordinary one with an expression default DEFAULT_GENERATED.
        columns = [f['Field'] for f in sql(live, database, f'SHOW COLUMNS FROM `{table}`')
                   if not re.search('(STORED|VIRTUAL) GENERATED', str(f.get('Extra', '')).upper())]
        filled[table] = (columns, rows)
        out.extend(inserts(table, columns, rows))
        print(f'fill: {table} {len(rows)}', flush=True)
    for name, kind in kinds.items():
        if 'VIEW' in kind.upper():
            out.append(sql(live, database, f'SHOW CREATE VIEW `{name}`')[0]['Create View'] + ';')
    # gate.sh runs only against a database that has this table, which the live one never does.
    out.append('CREATE TABLE timing_gate_copy (made datetime PRIMARY KEY);')
    out.append('INSERT INTO timing_gate_copy VALUES (UTC_TIMESTAMP());')
    out.append("CALL DOLT_ADD('-A'); CALL DOLT_COMMIT('-m', 'timing gate: the copy');")
    sql(copy, database, stdin='\n'.join(out))
    for table, (columns, rows) in filled.items():
        if differs(rows, sql(copy, database, f'SELECT * FROM `{table}`'), columns):
            sys.exit(f'fill: {table}: the copy does not hold what was read from the live server')


if __name__ == '__main__':
    main()
