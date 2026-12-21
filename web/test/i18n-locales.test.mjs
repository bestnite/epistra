import { test } from 'node:test';
import assert from 'node:assert/strict';
import { zhCN } from '../src/lib/i18n/zh-CN.ts';
import { zhTW } from '../src/lib/i18n/zh-TW.ts';
import { en } from '../src/lib/i18n/en.ts';
import { ja } from '../src/lib/i18n/ja.ts';
import { ko } from '../src/lib/i18n/ko.ts';
import { es } from '../src/lib/i18n/es.ts';
import { fr } from '../src/lib/i18n/fr.ts';
import { de } from '../src/lib/i18n/de.ts';
import { ptBR } from '../src/lib/i18n/pt-BR.ts';
import { ru } from '../src/lib/i18n/ru.ts';

const packs = { 'zh-CN': zhCN, 'zh-TW': zhTW, en, ja, ko, es, fr, de, 'pt-BR': ptBR, ru };
const nativeLabels = {
  'zh-CN': '简体中文',
  'zh-TW': '繁體中文',
  en: 'English',
  ja: '日本語',
  ko: '한국어',
  es: 'Español',
  fr: 'Français',
  de: 'Deutsch',
  'pt-BR': 'Português (Brasil)',
  ru: 'Русский'
};

function placeholders(text) {
  return [...String(text).matchAll(/\{(\w+)\}/g)].map((match) => match[1]).sort();
}

test('all locale packs cover the same keys and placeholders', () => {
  const source = packs['zh-CN'];
  const expectedKeys = Object.keys(source).sort();
  for (const [code, pack] of Object.entries(packs)) {
    assert.deepEqual(Object.keys(pack).sort(), expectedKeys, `${code} key set`);
    for (const key of expectedKeys) {
      assert.equal(typeof pack[key], 'string', `${code} ${key} type`);
      assert.ok(pack[key].trim().length > 0, `${code} ${key} empty`);
      assert.deepEqual(placeholders(pack[key]), placeholders(source[key]), `${code} ${key} placeholders`);
    }
  }
});

test('every locale offers all language labels with native names', () => {
  for (const [code, pack] of Object.entries(packs)) {
    for (const [labelCode, label] of Object.entries(nativeLabels)) {
      assert.equal(pack[`option.${labelCode}`], label, `${code} option.${labelCode}`);
    }
  }
});
