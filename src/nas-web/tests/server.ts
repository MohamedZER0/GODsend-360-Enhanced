import { expect, test as base } from '@playwright/test'
import { execFileSync, spawn } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { once } from 'node:events'
import { mkdtempSync, rmSync } from 'node:fs'
import { createServer, type AddressInfo } from 'node:net'
import { tmpdir } from 'node:os'
import { isAbsolute, join } from 'node:path'
import { seedLibrary } from './inventory'

interface NAS {
  origin: string
  username: string
  password: string
  count: number
}

async function loopbackAddress() {
  const listener = createServer().listen(0, '127.0.0.1')
  await once(listener, 'listening')
  const port = (listener.address() as AddressInfo).port
  listener.close()
  await once(listener, 'close')
  return '127.0.0.1:' + port
}

async function scan({ origin, username, password, count }: NAS) {
  const post = (path: string, input: object, headers: Record<string, string> = {}) =>
    fetch(origin + '/api/v1/' + path, {
      method: 'POST',
      redirect: 'error',
      headers: { Origin: origin, 'Content-Type': 'application/json', ...headers },
      body: JSON.stringify(input),
    })
  const login = await post('auth/login', { username, password })
  expect(login.status).toBe(200)
  const cookie = login.headers.get('set-cookie')?.split(';')[0]
  const { csrf } = await login.json()
  if (!csrf || !cookie) throw new Error('Missing authentication data')
  const started = await post('scans', { full: false }, { Cookie: cookie, 'X-CSRF-Token': csrf })
  expect(started.status).toBe(202)
  const { id } = await started.json()
  await expect
    .poll(
      async () => {
        const res = await fetch(origin + '/api/v1/scans/' + id, {
          headers: { Cookie: cookie },
          redirect: 'error',
        })
        expect(res.status).toBe(200)
        return res.json()
      },
      { timeout: 15_000 },
    )
    .toMatchObject({ status: 'completed', seen: count })
}

// Each test owns a fresh catalog and rate-limit window.
export const test = base.extend<{ nas: NAS }>({
  nas: [
    async ({}, use) => {
      const binary = process.env.NAS_BINARY
      if (!binary || !isAbsolute(binary))
        throw new Error('Set NAS_BINARY to the absolute path of the built NAS executable')
      const temp = mkdtempSync(join(tmpdir(), 'nas-browser-'))
      try {
        const root = join(temp, 'library')
        const address = await loopbackAddress()
        const nas = {
          origin: 'http://' + address,
          username: 'operator',
          password: randomBytes(32).toString('hex'),
          count: seedLibrary(root),
        }
        const args = ['-library', root, '-data', join(temp, 'data')]
        // Keep developer deployment settings out of the isolated browser fixture.
        const env = {
          ...process.env,
          NAS_PROXY_IP: '',
          NAS_ORIGIN: '',
          NAS_CA: '',
          NAS_XBOX_ENDPOINT: '',
          NAS_XBOX_PASSIVE: '',
        }
        execFileSync(binary, [...args, '-admin-init', nas.username], {
          env,
          input: nas.password,
          timeout: 30_000,
        })
        const server = spawn(
          binary,
          [...args, '-local-http', '-listen', address, '-origin', nas.origin],
          { env, stdio: ['ignore', 'ignore', 'inherit'] },
        )
        const closed = once(server, 'close')
        try {
          await expect
            .poll(
              async () => {
                if (server.exitCode !== null) throw new Error('NAS process exited during startup')
                return fetch(nas.origin + '/readyz', { redirect: 'error' }).then(
                  (r) => r.status,
                  () => 0,
                )
              },
              { timeout: 15_000 },
            )
            .toBe(200)
          await scan(nas)
          await use(nas)
        } finally {
          server.kill('SIGTERM')
          await closed
        }
      } finally {
        rmSync(temp, { recursive: true, force: true })
      }
    },
    { scope: 'test', timeout: 60_000 },
  ],
})
