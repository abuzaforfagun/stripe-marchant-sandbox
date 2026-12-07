import { execFileSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'

const COMPOSE_FILE = fileURLToPath(new URL('../../docker-compose.yml', import.meta.url))
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/

function psql(sql: string): string {
  return execFileSync(
    'docker',
    ['compose', '-f', COMPOSE_FILE, 'exec', '-T', 'db', 'psql', '-U', 'app', '-d', 'marchent', '-tAc', sql],
    { encoding: 'utf8' },
  ).trim()
}

export function orderIdFromUrl(url: string): string {
  const id = new URL(url).pathname.split('/').pop() ?? ''
  if (!UUID.test(id)) throw new Error(`not an order url: ${url}`)
  return id
}

// Counts and statuses only: never card, customer or secret data.
export function paymentsFor(orderId: string): number {
  if (!UUID.test(orderId)) throw new Error('bad order id')
  return Number(psql(`SELECT count(*) FROM payments WHERE order_id = '${orderId}'`))
}

export function ordersCreatedSince(since: Date): number {
  return Number(psql(`SELECT count(*) FROM orders WHERE created_at >= '${since.toISOString()}'`))
}

export function fulfilmentsFor(orderId: string): number {
  if (!UUID.test(orderId)) throw new Error('bad order id')
  return Number(psql(`SELECT count(*) FROM fulfilments WHERE order_id = '${orderId}'`))
}
