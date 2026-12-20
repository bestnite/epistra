// Feature-local strings for advanced search. Keep zh and en key sets identical.
export const searchZhCN = {
  'search.cc': '抄送',
  'search.hasAttachment': '仅看有附件',
  'search.matchMode': '匹配方式',
  'search.matchAll': '满足全部文本条件',
  'search.matchAny': '满足任一文本条件',
  'search.matchHint': '“匹配方式”仅作用于发件人、收件人、抄送、主题和内容；日期、未读、星标和附件条件始终需同时满足。',
  'search.localContentNote': '本地只检索已缓存元数据与摘要，不索引正文；完整正文搜索请使用服务商搜索。',
  'search.providerFilter.cc': '抄送',
  'search.providerFilter.attachment': '附件',
  'search.providerFilter.hasAttachment': '附件',
  'search.providerFilter.matchAny': '匹配方式',
  'search.providerFilter.match': '匹配方式'
} as const;

export type SearchExtraKey = keyof typeof searchZhCN;

export const searchEn: Record<SearchExtraKey, string> = {
  'search.cc': 'Cc',
  'search.hasAttachment': 'Has attachment',
  'search.matchMode': 'Match mode',
  'search.matchAll': 'Match all text conditions',
  'search.matchAny': 'Match any text condition',
  'search.matchHint': 'Match mode applies only to From, To, Cc, Subject and content; date, unread, flagged and attachment filters must always match.',
  'search.localContentNote': 'Local search only covers cached metadata and snippets, not message bodies; use provider search for full body search.',
  'search.providerFilter.cc': 'Cc',
  'search.providerFilter.attachment': 'Attachment',
  'search.providerFilter.hasAttachment': 'Attachment',
  'search.providerFilter.matchAny': 'Match mode',
  'search.providerFilter.match': 'Match mode'
};
