#!/usr/bin/env python3
"""Add descUSERNAME translation to all locale files."""
import json
import os

locales_dir = r"E:\OG118\3x-ui\internal\web\translation"

# Translations for "Client email (alias for EMAIL)" in each language
translations = {
    "en-US": "Client email (alias for EMAIL)",
    "ar-EG": "بريد العميل الإلكتروني (اسم مستعار لـ EMAIL)",
    "es-ES": "Correo electrónico del cliente (alias de EMAIL)",
    "fa-IR": "ایمیل کلاینت (نام مستعار برای EMAIL)",
    "id-ID": "Email klien (alias untuk EMAIL)",
    "ja-JP": "クライアントメール (EMAILのエイリアス)",
    "pt-BR": "Email do cliente (alias para EMAIL)",
    "ru-RU": "Email клиента (псевдоним для EMAIL)",
    "sk-SK": "Email klienta (alias pre EMAIL)",
    "tr-TR": "Müşteri e-postası (EMAIL için takma ad)",
    "uk-UA": "Email клієнта (псевдонім для EMAIL)",
    "vi-VN": "Email khách hàng (bí danh cho EMAIL)",
    "zh-CN": "客户邮箱 (EMAIL 的别名)",
    "zh-TW": "客戶郵箱 (EMAIL 的別名)",
}

for locale, translation in translations.items():
    filepath = os.path.join(locales_dir, f"{locale}.json")
    with open(filepath, 'r', encoding='utf-8') as f:
        content = f.read()

    # Find the location to insert (after descSUB_ID)
    search = '"descSUB_ID":'
    if search not in content:
        print(f"WARNING: descSUB_ID not found in {locale}")
        continue

    # Find the position after descSUB_ID line
    lines = content.split('\n')
    insert_idx = -1
    for i, line in enumerate(lines):
        if '"descSUB_ID":' in line:
            insert_idx = i + 1
            break

    if insert_idx == -1:
        print(f"WARNING: Could not find insert position in {locale}")
        continue

    # Check if already exists
    if any('descUSERNAME' in line for line in lines):
        print(f"SKIP: descUSERNAME already exists in {locale}")
        continue

    # Insert the new line
    indent = ' ' * 8  # 8 spaces for the nested object
    new_line = f'{indent}"descUSERNAME": "{translation}",'
    lines.insert(insert_idx, new_line)

    with open(filepath, 'w', encoding='utf-8') as f:
        f.write('\n'.join(lines))

    print(f"Added descUSERNAME to {locale}")

print("Done!")
