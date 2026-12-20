// Feature-local strings for compose options. Keep zh and en key sets identical.
export const composeZhCN = {
  'compose.sender': '发件人',
  'compose.senderHint': '留空则跟随所选发件邮箱的默认身份。',
  'compose.senderNameLabel': '显示名称',
  'compose.senderEmailLabel': '发件地址',
  'compose.senderNamePlaceholder': '默认：{name}',
  'compose.senderEmailPlaceholder': '默认：{email}',
  'compose.senderDefault': '默认身份：{address}',
  'compose.senderReset': '恢复默认发件人',
  'compose.priority': '优先级',
  'compose.priorityNormal': '普通',
  'compose.priorityHigh': '高',
  'compose.priorityLow': '低',
  'compose.requestReceipt': '请求已读回执',
  'compose.requestReceiptHint': '收件人客户端可能会忽略此请求。',
  'compose.fromNameNewline': '发件人显示名称不能包含换行。',
  'compose.fromEmailNewline': '发件地址不能包含换行。',
  'compose.fromEmailInvalid': '发件地址格式不正确：{value}'
} as const;

export type ComposeExtraKey = keyof typeof composeZhCN;

export const composeEn: Record<ComposeExtraKey, string> = {
  'compose.sender': 'From',
  'compose.senderHint': 'Leave blank to use the selected sending mailbox’s default identity.',
  'compose.senderNameLabel': 'Display name',
  'compose.senderEmailLabel': 'From address',
  'compose.senderNamePlaceholder': 'Default: {name}',
  'compose.senderEmailPlaceholder': 'Default: {email}',
  'compose.senderDefault': 'Default identity: {address}',
  'compose.senderReset': 'Reset to default sender',
  'compose.priority': 'Priority',
  'compose.priorityNormal': 'Normal',
  'compose.priorityHigh': 'High',
  'compose.priorityLow': 'Low',
  'compose.requestReceipt': 'Request read receipt',
  'compose.requestReceiptHint': 'Recipient clients may ignore this request.',
  'compose.fromNameNewline': 'Sender display name must not contain line breaks.',
  'compose.fromEmailNewline': 'Sender address must not contain line breaks.',
  'compose.fromEmailInvalid': 'Invalid sender address: {value}'
};
