import { useState, useEffect, useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { API_BASE, authedFetch } from '../api/client';
import './FolderPicker.css';

interface FileItem {
  name: string;
  path: string;
  is_dir: boolean;
  is_git: boolean;
  size: number;
}

interface Props {
  value: string;
  onChange: (path: string) => void;
}

export default function FolderPicker({ value, onChange }: Props) {
  const { t } = useTranslation();
  const [currentPath, setCurrentPath] = useState<string>('');
  const [items, setItems] = useState<FileItem[]>([]);
  const [breadcrumb, setBreadcrumb] = useState<FileItem[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // Set when the server refuses to list the path because it sits outside
  // the browsable allow-list. This is informational, not an error.
  const [notBrowsable, setNotBrowsable] = useState(false);

  useEffect(() => {
    // Default to ~/workspace: server enforces a path allow-list of
    // ~/workspace + every registered projects.local_path, so start in the
    // workspace root the user can actually browse.
    listDir('~/workspace');
  }, []);

  const listDir = useCallback(async (path: string) => {
    setLoading(true);
    setError(null);
    setNotBrowsable(false);
    try {
      const res = await authedFetch(`${API_BASE}/api/fs/ls?path=${encodeURIComponent(path)}`);
      const json = await res.json();
      if (!json.success) {
        // A path outside the server's allow-list is not a failure of the
        // form — the user may be typing a checkout that lives elsewhere and
        // still wants to add it. Show a neutral note instead of a red error.
        if (json.error?.code === 'PATH_NOT_ALLOWED') {
          setNotBrowsable(true);
          setItems([]);
          setBreadcrumb([]);
          return;
        }
        throw new Error(json.error?.message || 'Failed');
      }
      setCurrentPath(json.data.current);
      setItems(json.data.items || []);
      setBreadcrumb(json.data.breadcrumb || []);
    } catch (err: any) {
      setError(err.message);
    } finally {
      setLoading(false);
    }
  }, []);

  const handleSelect = (item: FileItem) => {
    if (item.is_dir) {
      listDir(item.path);
    }
  };

  const handlePick = (item: FileItem) => {
    if (item.is_git) {
      onChange(item.path);
    }
  };

  // If user has typed a path, validate it
  const handleInputChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    const p = e.target.value;
    onChange(p);
    // Try to navigate to parent
    const parent = p.lastIndexOf('/') > 0 ? p.substring(0, p.lastIndexOf('/')) : '/';
    if (parent !== currentPath) {
      listDir(parent);
    }
  };

  return (
    <div className="folder-picker">
      {/* Breadcrumb */}
      <div className="fp-breadcrumb">
        {breadcrumb.map((b, i) => (
          <span key={b.path}>
            {i > 0 && <span className="fp-sep">›</span>}
            <button className="fp-crumb" onClick={() => listDir(b.path)}>
              {b.name}
            </button>
          </span>
        ))}
      </div>

      {/* Path input */}
      <div className="fp-input-row">
        <input
          type="text"
          className="form-input"
          value={value}
          onChange={handleInputChange}
          placeholder={t('components.folderPicker.placeholder')}
        />
      </div>

      {/* File list */}
      <div className="fp-list">
        {loading && <div className="fp-loading">{t('components.folderPicker.loading')}</div>}
        {error && <div className="fp-error">❌ {error}</div>}
        {!loading && !error && notBrowsable && (
          <div className="fp-empty">{t('components.folderPicker.notBrowsable')}</div>
        )}

        {!loading && !error && !notBrowsable && items.length === 0 && (
          <div className="fp-empty">{t('components.folderPicker.emptyDir')}</div>
        )}

        {items.map(item => (
          <div
            key={item.path}
            className={`fp-item ${item.is_git ? 'is-git' : ''} ${item.is_dir ? 'is-dir' : ''} ${item.name === '..' ? 'is-parent' : ''}`}
            onClick={() => handleSelect(item)}
            onDoubleClick={() => item.is_git && handlePick(item)}
          >
            <span className="fp-icon">
              {!item.is_dir ? '📄' : item.is_git ? '🔷' : item.name === '..' ? '↩' : '📁'}
            </span>
            <span className="fp-name">{item.name}</span>
            {item.is_git && <span className="fp-git-badge">Git</span>}
            {item.is_git && (
              <button
                className="fp-pick-btn btn btn-primary btn-sm"
                onClick={(e) => { e.stopPropagation(); handlePick(item); }}
              >
                {t('components.folderPicker.choose')}
              </button>
            )}
          </div>
        ))}
      </div>

      {value && (
        <div className="fp-selected">
          {t('components.folderPicker.selected')}: <code>{value}</code>
        </div>
      )}
    </div>
  );
}
