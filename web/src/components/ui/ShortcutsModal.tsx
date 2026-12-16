import { Button, Modal } from 'antd';
import { useUiStore } from '../../store/ui';

const SHORTCUTS = [
  { keys: ['Ctrl / ⌘', 'U'], label: '上传文件到当前目录' },
  { keys: ['Ctrl / ⌘', 'N'], label: '新建文件夹' },
  { keys: ['Ctrl / ⌘', 'F'], label: '聚焦文件搜索框' },
  { keys: ['Ctrl / ⌘', 'A'], label: '全选当前列表' },
  { keys: ['F2'], label: '重命名所选项目' },
  { keys: ['Delete'], label: '将所选项目移入回收站' },
  { keys: ['Space / Enter'], label: '勾选当前行 / 打开目录或预览' },
  { keys: ['Esc'], label: '清除选择或退出当前编辑' },
];

export function ShortcutsModal() {
  const open = useUiStore((state) => state.shortcutsOpen);
  const setOpen = useUiStore((state) => state.setShortcutsOpen);

  return (
    <Modal
      open={open}
      title="键盘快捷键"
      footer={<Button type="primary" onClick={() => setOpen(false)}>知道了</Button>}
      onCancel={() => setOpen(false)}
      width={480}
    >
      <div className="shortcut-list">
        {SHORTCUTS.map((item) => (
          <div className="shortcut-row" key={item.label}>
            <span>{item.label}</span>
            <span className="shortcut-keys">
              {item.keys.map((key) => <kbd key={key}>{key}</kbd>)}
            </span>
          </div>
        ))}
      </div>
    </Modal>
  );
}
