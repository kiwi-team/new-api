/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { expect, test } from 'vitest'

import { toIntlLocale } from '@/i18n/languages'

import { formatBytes, formatRequestBodySize } from '../format'

test.each([
  ['en', '1.2 MB'],
  ['zhCN', '1.2 MB'],
  ['zhTW', '1.2 MB'],
  ['fr', '1,2 MB'],
  ['ja', '1.2 MB'],
  ['ru', '1,2 MB'],
  ['vi', '1,2 MB'],
  ['not a language', '1.2 MB'],
])('formatBytes in %s writes 1,200,000 bytes as %s', (language, expected) => {
  expect(formatBytes(1_200_000, toIntlLocale(language))).toBe(expected)
})

test('formatBytes keeps small sizes in bytes and moves up at each thousand', () => {
  expect(formatBytes(512)).toBe('512 B')
  expect(formatBytes(800_000)).toBe('800 KB')
  expect(formatBytes(3_000_000_000)).toBe('3 GB')
})

test.each([
  ['en', '1.50 MB'],
  ['zhCN', '1.50 MB'],
  ['zhTW', '1.50 MB'],
  ['fr', '1,50 MB'],
  ['ja', '1.50 MB'],
  ['ru', '1,50 MB'],
  ['vi', '1,50 MB'],
  ['not a language', '1.50 MB'],
])('request size in %s keeps two decimal places', (language, expected) => {
  expect(formatRequestBodySize(1_572_864, toIntlLocale(language))).toBe(
    expected
  )
})

test.each([
  [null, '—'],
  [undefined, '—'],
  [0, '0.00 KB'],
  [512, '0.50 KB'],
  [12_345, '12.06 KB'],
  [1_048_576, '1.00 MB'],
  [67_108_864, '64.00 MB'],
] as const)('request size for %s bytes shows %s', (bytes, expected) => {
  expect(formatRequestBodySize(bytes, 'en')).toBe(expected)
})
