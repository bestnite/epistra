// Feature-local strings for mailbox, reader, compose-picker and layout refinements.
// Keep zh and en key sets identical.
export const mailUiZhCN = {
  'mailbox.menuLabel': '邮箱操作',
  'mailbox.menuEditIdentity': '编辑身份',
  'mailbox.menuEditFolders': '编辑文件夹映射',
  'mailbox.menuRefresh': '刷新此邮箱',
  'mailbox.menuConnection': '连接与授权',
  'mailbox.menuCopyEmail': '复制邮箱地址',
  'mailbox.emailCopied': '邮箱地址已复制',
  'mailbox.expandFolders': '展开文件夹：{mailbox}',
  'mailbox.collapseFolders': '折叠文件夹：{mailbox}',

  'reader.filterSender': '筛选来自 {address} 的邮件',
  'reader.receivedVia': '接收邮箱：{address}',

  'filters.fromSender': '筛选来自此发信人的全部邮件',
  'filters.sameSubject': '筛选相同主题的邮件',

  'compose.pickSenderTitle': '选择发信邮箱',
  'compose.pickSenderDescription': '选择用于这封新邮件的发信邮箱。',
  'compose.defaultSender': '默认',

  'layout.resizeSidebar': '调整侧栏宽度',
  'layout.resizeList': '调整邮件列表宽度',
  'layout.resizeReader': '调整阅读栏宽度',
  'layout.resetWidthHint': '双击恢复默认宽度'
} as const;

export type MailUiExtraKey = keyof typeof mailUiZhCN;

export const mailUiEn: Record<MailUiExtraKey, string> = {
  'mailbox.menuLabel': 'Mailbox actions',
  'mailbox.menuEditIdentity': 'Edit identity',
  'mailbox.menuEditFolders': 'Edit folder mapping',
  'mailbox.menuRefresh': 'Refresh this mailbox',
  'mailbox.menuConnection': 'Connection and authorization',
  'mailbox.menuCopyEmail': 'Copy email address',
  'mailbox.emailCopied': 'Email address copied',
  'mailbox.expandFolders': 'Expand folders: {mailbox}',
  'mailbox.collapseFolders': 'Collapse folders: {mailbox}',

  'reader.filterSender': 'Filter mail from {address}',
  'reader.receivedVia': 'Received via {address}',

  'filters.fromSender': 'Filter all mail from this sender',
  'filters.sameSubject': 'Filter mail with the same subject',

  'compose.pickSenderTitle': 'Choose sending mailbox',
  'compose.pickSenderDescription': 'Choose which mailbox to send this new message from.',
  'compose.defaultSender': 'Default',

  'layout.resizeSidebar': 'Resize sidebar',
  'layout.resizeList': 'Resize message list',
  'layout.resizeReader': 'Resize reading pane',
  'layout.resetWidthHint': 'Double-click to reset width'
};
