import { createHash } from 'node:crypto'
import { mkdirSync, truncateSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const titles = [
  'Verdant Circuit',
  'Zenith Drift',
  'Ember Vale',
  'Aether Junction',
  'Arcfall',
  'Blue Meridian',
  'Cinder Trail',
  'Crimson Atlas',
  'Dawn Harbor',
  'Echo Summit',
  'Frostline Rally',
  'Glass Frontier',
  'Hollow Current',
  'Ion Highway',
  'Lumen Fleet',
  'Moonlit Run',
  'Neon Sails',
  'Orbital Vale',
  'Pine Valley',
  'Quartz Passage',
  'Riverstone',
  'Solar Harbor',
  'Tidal Bloom',
  'Umber Sky',
]

export const hostileTitle = 'Zircon <img src=x onerror="window.injected=true">'
const MiB = 1024 * 1024
const hex = (n: number) => n.toString(16).toUpperCase().padStart(8, '0')

// Sparse, unsigned fixtures contain only the metadata interpreted by the index.
export function seedLibrary(root: string) {
  let count = 0
  function add(index: number, type: number, name: string, size: number, copy = false) {
    const title = 0x4e000100 + index
    const folder = join(root, titles[index], hex(title), hex(type))
    mkdirSync(folder, { recursive: true })
    const file = join(folder, 'Sample' + ++count)
    const header = Buffer.alloc(0xa000)
    header.write('LIVE')
    createHash('sha1').update(name).digest().copy(header, 0x32c)
    header.writeUInt32BE(header.length, 0x340)
    header.writeUInt32BE(type, 0x344)
    header.writeUInt32BE(2, 0x348)
    header.writeUInt32BE(0xc4000010 + index, 0x354)
    header.writeUInt32BE(1, 0x358)
    header.writeUInt32BE(title, 0x360)
    header[0x379] = 0x24
    Buffer.from(name, 'utf16le').swap16().copy(header, 0x411)
    Buffer.from('Aurora Fields', 'utf16le').swap16().copy(header, 0x1611)
    if (type === 0xb0000) {
      header.write('TUPD', 0x971a)
      header.writeUInt32BE(1, 0x971e)
      header.writeUInt32BE(2, 0x9722)
    }
    if (type === 0x7000) {
      header[0x366] = header[0x367] = 1
      header.writeUInt32BE(1, 0x3a9)
      header.writeUInt32BE(1, 0x39d)
      header.writeBigUInt64BE(BigInt(size * MiB), 0x3a1)
      // One deliberately missing segment directory exercises the issues view.
      if (size) {
        mkdirSync(file + '.data')
        const segment = join(file + '.data', 'Data0000')
        writeFileSync(segment, '')
        truncateSync(segment, size * MiB)
      }
    }
    writeFileSync(file, header)
    if (type !== 0x7000) truncateSync(file, size * MiB)
    if (copy) {
      writeFileSync(file + '-copy', header)
      truncateSync(file + '-copy', size * MiB)
      count++
    }
  }

  titles.forEach((title, i) => {
    if (i < 18) add(i, 0x7000, title, i === 17 ? 0 : 4100 + ((i * 377) % 3300))
    else add(i, 0xd0000, title, 356 + i * 17)
    if (i % 2 === 0) add(i, 2, title + ' · Expansion', 240 + i * 13, i === 6)
    if (i % 3 === 0) add(i, 0xb0000, title + ' · Update', 12 + i)
    if (i % 4 === 0) add(i, 0x9000, title + ' · Racing suit', 3)
  })
  add(1, 0x30000, 'Zenith Drift · Midnight theme', 6)
  add(2, 0xc0000, 'Ember Vale · Launch trailer', 102)
  add(4, 0x20000, hostileTitle, 1)
  return count
}
