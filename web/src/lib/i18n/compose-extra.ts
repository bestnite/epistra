// Feature-local strings for compose options. Keep zh and en key sets identical.
export const composeZhCN = {
  'compose.senderCustomize': '自定义发件人',
  'compose.senderDone': '完成',
  'compose.senderName': '名称',
  'compose.senderAddress': '地址',
  'compose.senderReset': '恢复默认',
  'compose.priority': '优先级',
  'compose.priorityNormal': '普通',
  'compose.priorityHigh': '高',
  'compose.priorityLow': '低',
  'compose.requestReceipt': '请求已读回执',
  'compose.requestReceiptHint': '收件人可能忽略此请求。',
  'compose.fromNameNewline': '名称不能包含换行。',
  'compose.fromEmailNewline': '地址不能包含换行。',
  'compose.fromEmailInvalid': '地址格式不正确：{value}'
} as const;

export type ComposeExtraKey = keyof typeof composeZhCN;

export const composeEn: Record<ComposeExtraKey, string> = {
  'compose.senderCustomize': 'Custom sender',
  'compose.senderDone': 'Done',
  'compose.senderName': 'Name',
  'compose.senderAddress': 'Address',
  'compose.senderReset': 'Reset',
  'compose.priority': 'Priority',
  'compose.priorityNormal': 'Normal',
  'compose.priorityHigh': 'High',
  'compose.priorityLow': 'Low',
  'compose.requestReceipt': 'Request read receipt',
  'compose.requestReceiptHint': 'Recipients may ignore this request.',
  'compose.fromNameNewline': 'Name must not contain line breaks.',
  'compose.fromEmailNewline': 'Address must not contain line breaks.',
  'compose.fromEmailInvalid': 'Invalid address: {value}'
};
